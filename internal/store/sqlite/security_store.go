package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/orka-agents/orka/internal/store"
)

const (
	securityScanRunPhasePending         = "pending"
	securityScanRunPhaseRunning         = "running"
	securityReviewStatusPending         = "pending"
	securityPatchProposalStatusPROpened = "pr_opened"
)

func parseOffsetCursor(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	offset, err := strconv.Atoi(cursor)
	if err != nil || offset < 0 {
		return 0, store.ValidationErrorf("invalid cursor")
	}
	return offset, nil
}

func nextOffsetCursor(offset, count, limit int) string {
	if limit <= 0 || count < limit {
		return ""
	}
	return strconv.Itoa(offset + count)
}

func shortStoreHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:12]
}

func marshalSecurityJSON(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func unmarshalSecurityJSON(payload string, value any) error {
	if strings.TrimSpace(payload) == "" {
		payload = "[]"
	}
	return json.Unmarshal([]byte(payload), value)
}

func utcTime(value time.Time) time.Time {
	return value.UTC()
}

func utcTimePtr(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	utc := value.UTC()
	return &utc
}

func (s *Store) CreateScanRun(ctx context.Context, run *store.ScanRun) error {
	_, err := writeOperationInto(ctx, s, "CreateScanRun", nil, run, func(ctx context.Context) (noResult, error) {
		return noResult{}, s.securityWriteStore(ctx).createScanRunWrite(ctx, run)
	})
	return err
}

func (s *Store) createScanRunWrite(ctx context.Context, run *store.ScanRun) error {
	run.StartedAt = utcTime(run.StartedAt)
	run.CompletedAt = utcTimePtr(run.CompletedAt)
	now := time.Now().UTC()
	if run.StartedAt.IsZero() {
		run.StartedAt = now
	}
	query := `INSERT INTO security_scan_runs
		 (id, namespace, repository_scan, task_name, mode, phase, base_commit, head_commit, commit_count,
		  slice_count, reviewed_slice_count, skipped_slice_count, accepted_findings, dropped_findings,
		  scanner_policy_version, policy_digest, idempotency_key, summary, error_message, started_at, completed_at,
		  repository_scan_uid, repository_scan_generation, repository_scan_spec_digest)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	args := []any{
		run.ID, run.Namespace, run.RepositoryScan, run.TaskName, run.Mode, run.Phase,
		run.BaseCommit, run.HeadCommit, run.CommitCount, run.SliceCount, run.ReviewedSliceCount,
		run.SkippedSliceCount, run.AcceptedFindings, run.DroppedFindings,
		run.ScannerPolicyVersion, run.PolicyDigest, run.IdempotencyKey, run.Summary, run.ErrorMessage,
		run.StartedAt, run.CompletedAt, run.RepositoryScanUID, run.RepositoryScanGeneration, run.RepositoryScanSpecDigest,
	}
	if run.Phase == securityScanRunPhasePending || run.Phase == securityScanRunPhaseRunning {
		query = `INSERT INTO security_scan_runs
		 (id, namespace, repository_scan, task_name, mode, phase, base_commit, head_commit, commit_count,
		  slice_count, reviewed_slice_count, skipped_slice_count, accepted_findings, dropped_findings,
		  scanner_policy_version, policy_digest, idempotency_key, summary, error_message, started_at, completed_at,
		  repository_scan_uid, repository_scan_generation, repository_scan_spec_digest)
		 SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		 WHERE NOT EXISTS (
		   SELECT 1 FROM security_scan_runs
		   WHERE namespace = ? AND repository_scan = ? AND phase IN ('pending', 'running')
		 )`
		args = append(args, run.Namespace, run.RepositoryScan)
	}
	result, err := s.securityDB().ExecContext(ctx, query, args...)
	if err != nil && isSQLiteConstraintError(err) {
		return fmt.Errorf("%w: active security scan run already exists", store.ErrConflict)
	}
	if err != nil {
		return err
	}
	created, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if created != 1 {
		return fmt.Errorf("%w: active security scan run already exists", store.ErrConflict)
	}
	return nil
}

func (s *Store) UpdateScanRun(ctx context.Context, run *store.ScanRun) error {
	_, err := writeOperationInto(ctx, s, "UpdateScanRun", nil, run, func(ctx context.Context) (noResult, error) {
		return noResult{}, s.securityWriteStore(ctx).updateScanRunWrite(ctx, run)
	})
	return err
}

func (s *Store) updateScanRunWrite(ctx context.Context, run *store.ScanRun) error {
	run.StartedAt = utcTime(run.StartedAt)
	run.CompletedAt = utcTimePtr(run.CompletedAt)
	return s.withSecurityTransaction(ctx, func(tx *Store) error {
		result, err := tx.securityDB().ExecContext(ctx,
			`UPDATE security_scan_runs
			 SET task_name = ?, mode = ?, phase = ?, base_commit = ?, head_commit = ?, commit_count = ?,
			     slice_count = ?, reviewed_slice_count = ?, skipped_slice_count = ?, accepted_findings = ?, dropped_findings = ?,
			     scanner_policy_version = ?, policy_digest = ?, idempotency_key = ?,
			     summary = ?, error_message = ?, completed_at = ?
			 WHERE namespace = ? AND id = ? AND repository_scan = ?
			   AND repository_scan_uid = ? AND repository_scan_generation = ?
			   AND cancellation_version = 0
			   AND (? NOT IN ('pending', 'running') OR (
			     security_scan_runs.phase IN ('pending', 'running') AND NOT EXISTS (
			       SELECT 1 FROM security_scan_runs other
			       WHERE other.namespace = security_scan_runs.namespace
			         AND other.repository_scan = security_scan_runs.repository_scan
			         AND other.id <> security_scan_runs.id AND other.phase IN ('pending', 'running')
			     ) AND NOT EXISTS (
			       SELECT 1 FROM security_scan_runs newer
			       WHERE newer.namespace = security_scan_runs.namespace
			         AND newer.repository_scan = security_scan_runs.repository_scan
			         AND newer.rowid > security_scan_runs.rowid
			     )
			   ))`,
			run.TaskName, run.Mode, run.Phase, run.BaseCommit, run.HeadCommit, run.CommitCount,
			run.SliceCount, run.ReviewedSliceCount, run.SkippedSliceCount, run.AcceptedFindings, run.DroppedFindings,
			run.ScannerPolicyVersion, run.PolicyDigest, run.IdempotencyKey,
			run.Summary, run.ErrorMessage, run.CompletedAt, run.Namespace, run.ID, run.RepositoryScan,
			run.RepositoryScanUID, run.RepositoryScanGeneration, run.Phase,
		)
		if err != nil {
			return err
		}
		updated, err := result.RowsAffected()
		if err != nil || updated == 1 {
			return err
		}
		if _, err := tx.GetScanRun(ctx, run.Namespace, run.ID); err != nil {
			return err
		}
		return fmt.Errorf("%w: scan run identity changed, cancellation was requested, or a newer run was admitted", store.ErrConflict)
	})
}

func (s *Store) GetScanRun(ctx context.Context, namespace, id string) (*store.ScanRun, error) {
	var run store.ScanRun
	err := s.securityDB().QueryRowContext(ctx,
		`SELECT id, namespace, repository_scan, task_name, mode, phase, started_at, completed_at,
		        base_commit, head_commit, commit_count, slice_count, reviewed_slice_count, skipped_slice_count,
		        accepted_findings, dropped_findings, scanner_policy_version, policy_digest, idempotency_key,
		        summary, error_message, repository_scan_uid, repository_scan_generation, repository_scan_spec_digest, cancellation_version, cancellation_pending
		 FROM security_scan_runs WHERE namespace = ? AND id = ?`,
		namespace, id,
	).Scan(
		&run.ID, &run.Namespace, &run.RepositoryScan, &run.TaskName, &run.Mode, &run.Phase,
		&run.StartedAt, &run.CompletedAt, &run.BaseCommit, &run.HeadCommit, &run.CommitCount,
		&run.SliceCount, &run.ReviewedSliceCount, &run.SkippedSliceCount, &run.AcceptedFindings,
		&run.DroppedFindings, &run.ScannerPolicyVersion, &run.PolicyDigest, &run.IdempotencyKey,
		&run.Summary, &run.ErrorMessage, &run.RepositoryScanUID, &run.RepositoryScanGeneration, &run.RepositoryScanSpecDigest,
		&run.CancellationVersion, &run.CancellationPending,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &run, nil
}

func (s *Store) ListScanRuns(ctx context.Context, namespace, repositoryScan string, limit int, cursor string) ([]store.ScanRun, string, error) {
	offset, err := parseOffsetCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	if limit <= 0 {
		limit = 20
	}
	runs, err := s.listScanRuns(ctx, namespace, repositoryScan, "", limit, offset)
	if err != nil {
		return nil, "", err
	}
	return runs, nextOffsetCursor(offset, len(runs), limit), nil
}

func (s *Store) ListActiveScanRuns(ctx context.Context, namespace, repositoryScan string) ([]store.ScanRun, error) {
	return s.listScanRuns(ctx, namespace, repositoryScan, `phase IN ('pending', 'running')`, -1, 0)
}

func (s *Store) ListScanRunsPendingCancellation(ctx context.Context, namespace, repositoryScan string) ([]store.ScanRun, error) {
	return s.listScanRuns(ctx, namespace, repositoryScan, `cancellation_pending = TRUE`, -1, 0)
}

func (s *Store) listScanRuns(ctx context.Context, namespace, repositoryScan, predicate string, limit, offset int) ([]store.ScanRun, error) {
	query := `SELECT id, namespace, repository_scan, task_name, mode, phase, started_at, completed_at,
		        base_commit, head_commit, commit_count, slice_count, reviewed_slice_count, skipped_slice_count,
		        accepted_findings, dropped_findings, scanner_policy_version, policy_digest, idempotency_key,
		        summary, error_message, repository_scan_uid, repository_scan_generation, repository_scan_spec_digest, cancellation_version, cancellation_pending
		 FROM security_scan_runs
		 WHERE namespace = ? AND repository_scan = ?`
	if predicate != "" {
		query += ` AND ` + predicate
	}
	query += ` ORDER BY rowid DESC LIMIT ? OFFSET ?`
	rows, err := s.securityDB().QueryContext(ctx, query, namespace, repositoryScan, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck

	var runs []store.ScanRun
	for rows.Next() {
		var run store.ScanRun
		if err := rows.Scan(
			&run.ID, &run.Namespace, &run.RepositoryScan, &run.TaskName, &run.Mode, &run.Phase,
			&run.StartedAt, &run.CompletedAt, &run.BaseCommit, &run.HeadCommit, &run.CommitCount,
			&run.SliceCount, &run.ReviewedSliceCount, &run.SkippedSliceCount, &run.AcceptedFindings,
			&run.DroppedFindings, &run.ScannerPolicyVersion, &run.PolicyDigest, &run.IdempotencyKey,
			&run.Summary, &run.ErrorMessage, &run.RepositoryScanUID, &run.RepositoryScanGeneration, &run.RepositoryScanSpecDigest,
			&run.CancellationVersion, &run.CancellationPending,
		); err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return runs, nil
}

func (s *Store) RequestScanRunCancellation(ctx context.Context, run *store.ScanRun, reason string) error {
	_, err := writeOperationInto(ctx, s, "RequestScanRunCancellation", nil, run, func(ctx context.Context) (noResult, error) {
		return noResult{}, s.securityWriteStore(ctx).requestScanRunCancellationWrite(ctx, run, reason)
	})
	return err
}

func (s *Store) requestScanRunCancellationWrite(ctx context.Context, run *store.ScanRun, reason string) error {
	version := run.CancellationVersion
	if err := s.withSecurityTransaction(ctx, func(tx *Store) error {
		err := tx.securityDB().QueryRowContext(ctx, `UPDATE security_scan_runs
			SET cancellation_version = cancellation_version + 1, cancellation_pending = TRUE,
			    error_message = CASE WHEN phase IN ('pending', 'running') AND cancellation_version = 0 THEN ? ELSE error_message END,
			    summary = CASE WHEN phase IN ('pending', 'running') AND cancellation_version = 0 THEN ? ELSE summary END
			WHERE namespace = ? AND id = ? AND repository_scan = ?
			  AND repository_scan_uid = ? AND repository_scan_generation = ?
			RETURNING cancellation_version`, reason, reason, run.Namespace, run.ID, run.RepositoryScan,
			run.RepositoryScanUID, run.RepositoryScanGeneration).Scan(&version)
		if errors.Is(err, sql.ErrNoRows) {
			if _, err := tx.GetScanRun(ctx, run.Namespace, run.ID); err != nil {
				return err
			}
			return fmt.Errorf("%w: scan run identity changed before cancellation", store.ErrConflict)
		}
		return err
	}); err != nil {
		return err
	}
	run.CancellationVersion = version
	run.CancellationPending = true
	return nil
}

func (s *Store) CompleteScanRunCancellation(ctx context.Context, run *store.ScanRun) error {
	_, err := writeOperationInto(ctx, s, "CompleteScanRunCancellation", nil, run, func(ctx context.Context) (noResult, error) {
		return noResult{}, s.securityWriteStore(ctx).completeScanRunCancellationWrite(ctx, run)
	})
	return err
}

func (s *Store) completeScanRunCancellationWrite(ctx context.Context, run *store.ScanRun) error {
	if err := s.withSecurityTransaction(ctx, func(tx *Store) error {
		result, err := tx.securityDB().ExecContext(ctx, `UPDATE security_scan_runs
			SET cancellation_pending = FALSE,
			    phase = CASE WHEN phase IN ('pending', 'running') THEN 'failed' ELSE phase END,
			    completed_at = CASE WHEN phase IN ('pending', 'running') THEN ? ELSE completed_at END
			WHERE namespace = ? AND id = ? AND repository_scan = ?
			  AND repository_scan_uid = ? AND repository_scan_generation = ?
			  AND cancellation_version = ? AND cancellation_version > 0`, time.Now().UTC(),
			run.Namespace, run.ID, run.RepositoryScan, run.RepositoryScanUID, run.RepositoryScanGeneration, run.CancellationVersion)
		if err != nil {
			return err
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if updated != 1 {
			if _, err := tx.GetScanRun(ctx, run.Namespace, run.ID); err != nil {
				return err
			}
			return fmt.Errorf("%w: scan run cancellation changed during cleanup", store.ErrConflict)
		}
		return nil
	}); err != nil {
		return err
	}
	run.CancellationPending = false
	return nil
}

func (s *Store) UpsertReviewSlice(ctx context.Context, slice *store.ReviewSlice) error {
	_, err := writeOperationInto(ctx, s, "UpsertReviewSlice", nil, slice, func(ctx context.Context) (noResult, error) {
		return noResult{}, s.securityWriteStore(ctx).upsertReviewSliceWrite(ctx, slice)
	})
	return err
}

func (s *Store) upsertReviewSliceWrite(ctx context.Context, slice *store.ReviewSlice) error {
	if slice.SchemaVersion == 0 {
		slice.SchemaVersion = 1
	}
	if slice.Kind == "" {
		slice.Kind = "unknown"
	}
	if slice.Confidence == "" {
		slice.Confidence = "medium"
	}
	if slice.Status == "" {
		slice.Status = securityReviewStatusPending
	}

	entrypointsJSON, err := marshalSecurityJSON(slice.Entrypoints)
	if err != nil {
		return err
	}
	ownedFilesJSON, err := marshalSecurityJSON(slice.OwnedFiles)
	if err != nil {
		return err
	}
	contextFilesJSON, err := marshalSecurityJSON(slice.ContextFiles)
	if err != nil {
		return err
	}
	testsJSON, err := marshalSecurityJSON(slice.Tests)
	if err != nil {
		return err
	}
	tagsJSON, err := marshalSecurityJSON(slice.Tags)
	if err != nil {
		return err
	}
	trustBoundariesJSON, err := marshalSecurityJSON(slice.TrustBoundaries)
	if err != nil {
		return err
	}
	changedFilesJSON, err := marshalSecurityJSON(slice.ChangedFiles)
	if err != nil {
		return err
	}
	changedLineRangesJSON, err := marshalSecurityJSON(slice.ChangedLineRanges)
	if err != nil {
		return err
	}

	slice.CreatedAt = utcTime(slice.CreatedAt)
	slice.LastReviewedAt = utcTimePtr(slice.LastReviewedAt)
	now := s.securityNow()
	if slice.CreatedAt.IsZero() {
		slice.CreatedAt = now
	}
	slice.UpdatedAt = now

	_, err = s.securityDB().ExecContext(ctx,
		`INSERT INTO security_review_slices
		 (id, namespace, repository_scan, source, title, summary, kind, confidence, status,
		  entrypoints_json, owned_files_json, context_files_json, tests_json, tags_json,
		  trust_boundaries_json, changed_files_json, changed_line_ranges_json, review_context_json,
		  review_context_hash, last_scan_run_id, last_reviewed_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(namespace, repository_scan, id) DO UPDATE SET
		   source = excluded.source,
		   title = excluded.title,
		   summary = excluded.summary,
		   kind = excluded.kind,
		   confidence = excluded.confidence,
		   status = excluded.status,
		   entrypoints_json = excluded.entrypoints_json,
		   owned_files_json = excluded.owned_files_json,
		   context_files_json = excluded.context_files_json,
		   tests_json = excluded.tests_json,
		   tags_json = excluded.tags_json,
		   trust_boundaries_json = excluded.trust_boundaries_json,
		   changed_files_json = excluded.changed_files_json,
		   changed_line_ranges_json = excluded.changed_line_ranges_json,
		   review_context_json = excluded.review_context_json,
		   review_context_hash = excluded.review_context_hash,
		   last_scan_run_id = excluded.last_scan_run_id,
		   last_reviewed_at = COALESCE(excluded.last_reviewed_at, security_review_slices.last_reviewed_at),
		   updated_at = excluded.updated_at`,
		slice.ID, slice.Namespace, slice.RepositoryScan, slice.Source, slice.Title, slice.Summary,
		slice.Kind, slice.Confidence, slice.Status, entrypointsJSON, ownedFilesJSON, contextFilesJSON,
		testsJSON, tagsJSON, trustBoundariesJSON, changedFilesJSON, changedLineRangesJSON,
		slice.ReviewContextJSON, slice.ReviewContextHash, slice.LastScanRunID, slice.LastReviewedAt,
		slice.CreatedAt, slice.UpdatedAt,
	)
	return err
}

func scanReviewSlice(scanner interface {
	Scan(dest ...any) error
}) (*store.ReviewSlice, error) {
	var (
		slice                 store.ReviewSlice
		entrypointsJSON       string
		ownedFilesJSON        string
		contextFilesJSON      string
		testsJSON             string
		tagsJSON              string
		trustBoundariesJSON   string
		changedFilesJSON      string
		changedLineRangesJSON string
	)
	err := scanner.Scan(
		&slice.ID, &slice.Namespace, &slice.RepositoryScan, &slice.Source, &slice.Title,
		&slice.Summary, &slice.Kind, &slice.Confidence, &slice.Status, &entrypointsJSON,
		&ownedFilesJSON, &contextFilesJSON, &testsJSON, &tagsJSON, &trustBoundariesJSON,
		&changedFilesJSON, &changedLineRangesJSON, &slice.ReviewContextJSON, &slice.ReviewContextHash,
		&slice.LastScanRunID, &slice.LastReviewedAt, &slice.CreatedAt, &slice.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	slice.SchemaVersion = 1
	if err := unmarshalSecurityJSON(entrypointsJSON, &slice.Entrypoints); err != nil {
		return nil, err
	}
	if err := unmarshalSecurityJSON(ownedFilesJSON, &slice.OwnedFiles); err != nil {
		return nil, err
	}
	if err := unmarshalSecurityJSON(contextFilesJSON, &slice.ContextFiles); err != nil {
		return nil, err
	}
	if err := unmarshalSecurityJSON(testsJSON, &slice.Tests); err != nil {
		return nil, err
	}
	if err := unmarshalSecurityJSON(tagsJSON, &slice.Tags); err != nil {
		return nil, err
	}
	if err := unmarshalSecurityJSON(trustBoundariesJSON, &slice.TrustBoundaries); err != nil {
		return nil, err
	}
	if err := unmarshalSecurityJSON(changedFilesJSON, &slice.ChangedFiles); err != nil {
		return nil, err
	}
	if err := unmarshalSecurityJSON(changedLineRangesJSON, &slice.ChangedLineRanges); err != nil {
		return nil, err
	}
	return &slice, nil
}

func (s *Store) ListReviewSlices(ctx context.Context, filter store.ReviewSliceFilter) ([]store.ReviewSlice, string, error) {
	offset, err := parseOffsetCursor(filter.Cursor)
	if err != nil {
		return nil, "", err
	}
	if filter.Limit <= 0 {
		filter.Limit = 100
	}

	query := strings.Builder{}
	query.WriteString(`SELECT id, namespace, repository_scan, source, title, summary, kind, confidence, status,
		entrypoints_json, owned_files_json, context_files_json, tests_json, tags_json, trust_boundaries_json,
		changed_files_json, changed_line_ranges_json, review_context_json, review_context_hash,
		last_scan_run_id, last_reviewed_at, created_at, updated_at
		FROM security_review_slices WHERE namespace = ? AND repository_scan = ?`)
	args := []any{filter.Namespace, filter.RepositoryScan}
	if filter.Status != "" {
		query.WriteString(` AND status = ?`)
		args = append(args, filter.Status)
	}
	if filter.LastScanRunID != "" {
		query.WriteString(` AND last_scan_run_id = ?`)
		args = append(args, filter.LastScanRunID)
	}
	query.WriteString(` ORDER BY updated_at DESC, id DESC LIMIT ? OFFSET ?`)
	args = append(args, filter.Limit, offset)

	rows, err := s.securityDB().QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close() //nolint:errcheck

	var slices []store.ReviewSlice
	for rows.Next() {
		slice, err := scanReviewSlice(rows)
		if err != nil {
			return nil, "", err
		}
		slices = append(slices, *slice)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	return slices, nextOffsetCursor(offset, len(slices), filter.Limit), nil
}

func (s *Store) GetReviewSlice(ctx context.Context, namespace, repositoryScan, id string) (*store.ReviewSlice, error) {
	row := s.securityDB().QueryRowContext(ctx,
		`SELECT id, namespace, repository_scan, source, title, summary, kind, confidence, status,
		        entrypoints_json, owned_files_json, context_files_json, tests_json, tags_json, trust_boundaries_json,
		        changed_files_json, changed_line_ranges_json, review_context_json, review_context_hash,
		        last_scan_run_id, last_reviewed_at, created_at, updated_at
		 FROM security_review_slices
		 WHERE namespace = ? AND repository_scan = ? AND id = ?`,
		namespace, repositoryScan, id,
	)
	slice, err := scanReviewSlice(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return slice, nil
}

func (s *Store) UpdateReviewSliceStatus(ctx context.Context, namespace, repositoryScan, id, lastScanRunID, status string) error {
	return writeOperationErr(ctx, s, "UpdateReviewSliceStatus", func(ctx context.Context) error {
		return s.securityWriteStore(ctx).updateReviewSliceStatusWrite(ctx, namespace, repositoryScan, id, lastScanRunID, status)
	})
}

func (s *Store) updateReviewSliceStatusWrite(ctx context.Context, namespace, repositoryScan, id, lastScanRunID, status string) error {
	now := s.securityNow()
	res, err := s.securityDB().ExecContext(ctx,
		`UPDATE security_review_slices
		 SET status = ?, last_reviewed_at = CASE WHEN ? IN ('reviewed', 'completed') THEN ? ELSE last_reviewed_at END,
		     updated_at = ?
		 WHERE namespace = ? AND repository_scan = ? AND id = ? AND last_scan_run_id = ?`,
		status, status, now, now, namespace, repositoryScan, id, lastScanRunID,
	)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return store.ErrNotFound
	}
	return nil
}

func (s *Store) GetLatestThreatModel(ctx context.Context, namespace, repositoryScan string) (*store.ThreatModel, error) {
	var model store.ThreatModel
	err := s.securityDB().QueryRowContext(ctx,
		`SELECT namespace, repository_scan, version, content, source, generated_by_scan, created_at, updated_at
		 FROM security_threat_models
		 WHERE namespace = ? AND repository_scan = ?
		 ORDER BY version DESC
		 LIMIT 1`,
		namespace, repositoryScan,
	).Scan(
		&model.Namespace, &model.RepositoryScan, &model.Version, &model.Content, &model.Source,
		&model.GeneratedByScan, &model.CreatedAt, &model.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &model, nil
}

func (s *Store) SaveThreatModel(ctx context.Context, model *store.ThreatModel) error {
	_, err := writeOperationInto(ctx, s, "SaveThreatModel", nil, model, func(ctx context.Context) (noResult, error) {
		return noResult{}, s.securityWriteStore(ctx).saveThreatModelWrite(ctx, model)
	})
	return err
}

func (s *Store) saveThreatModelWrite(ctx context.Context, model *store.ThreatModel) error {
	return s.withSecurityTransaction(ctx, func(tx *Store) error {
		return tx.saveThreatModel(ctx, model, nil)
	})
}

func (s *Store) SaveThreatModelIfVersion(ctx context.Context, model *store.ThreatModel, expectedVersion int64) error {
	_, err := writeOperationInto(ctx, s, "SaveThreatModelIfVersion", nil, model, func(ctx context.Context) (noResult, error) {
		return noResult{}, s.securityWriteStore(ctx).saveThreatModelIfVersionWrite(ctx, model, expectedVersion)
	})
	return err
}

func (s *Store) saveThreatModelIfVersionWrite(ctx context.Context, model *store.ThreatModel, expectedVersion int64) error {
	return s.withSecurityTransaction(ctx, func(tx *Store) error {
		return tx.saveThreatModel(ctx, model, &expectedVersion)
	})
}

func (s *Store) saveThreatModel(ctx context.Context, model *store.ThreatModel, expectedVersion *int64) error {
	var latestVersion int64
	err := s.securityDB().QueryRowContext(ctx,
		`SELECT version FROM security_threat_models WHERE namespace = ? AND repository_scan = ? ORDER BY version DESC LIMIT 1`,
		model.Namespace, model.RepositoryScan,
	).Scan(&latestVersion)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		latestVersion = 0
	case err != nil:
		return err
	}
	if expectedVersion != nil && *expectedVersion != latestVersion {
		return fmt.Errorf("%w: threat model version is %d, expected %d", store.ErrConflict, latestVersion, *expectedVersion)
	}

	if model.Version == 0 {
		model.Version = latestVersion + 1
	}

	model.CreatedAt = utcTime(model.CreatedAt)
	now := s.securityNow()
	if model.CreatedAt.IsZero() {
		model.CreatedAt = now
	}
	model.UpdatedAt = now

	if _, err := s.securityDB().ExecContext(ctx,
		`DELETE FROM security_threat_models WHERE namespace = ? AND repository_scan = ?`,
		model.Namespace, model.RepositoryScan,
	); err != nil {
		return err
	}

	if _, err := s.securityDB().ExecContext(ctx,
		`INSERT INTO security_threat_models
		 (namespace, repository_scan, version, content, source, generated_by_scan, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		model.Namespace, model.RepositoryScan, model.Version, model.Content, model.Source,
		model.GeneratedByScan, model.CreatedAt, model.UpdatedAt,
	); err != nil {
		return err
	}

	return nil
}

func marshalEvidence(evidence []store.FindingEvidenceRef) (string, error) {
	if len(evidence) == 0 {
		return "[]", nil
	}
	data, err := json.Marshal(evidence)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func unmarshalEvidence(payload string) ([]store.FindingEvidenceRef, error) {
	if strings.TrimSpace(payload) == "" {
		return nil, nil
	}
	var evidence []store.FindingEvidenceRef
	if err := json.Unmarshal([]byte(payload), &evidence); err != nil {
		return nil, err
	}
	return evidence, nil
}

func (s *Store) UpsertFinding(ctx context.Context, finding *store.Finding) error {
	_, err := writeOperationInto(ctx, s, "UpsertFinding", nil, finding, func(ctx context.Context) (noResult, error) {
		return noResult{}, s.securityWriteStore(ctx).upsertFindingWrite(ctx, finding)
	})
	return err
}

func (s *Store) upsertFindingWrite(ctx context.Context, finding *store.Finding) error {
	return s.upsertFinding(ctx, finding, false)
}

func (s *Store) UpsertObservedFinding(ctx context.Context, finding *store.Finding) error {
	_, err := writeOperationInto(ctx, s, "UpsertObservedFinding", nil, finding, func(ctx context.Context) (noResult, error) {
		return noResult{}, s.securityWriteStore(ctx).upsertObservedFindingWrite(ctx, finding)
	})
	return err
}

func (s *Store) upsertObservedFindingWrite(ctx context.Context, finding *store.Finding) error {
	return s.upsertFinding(ctx, finding, true)
}

func (s *Store) upsertFinding(ctx context.Context, finding *store.Finding, observed bool) error {
	if finding.DuplicateOf == "" {
		return s.persistFinding(ctx, finding, observed)
	}
	return s.withSecurityTransaction(ctx, func(tx *Store) error {
		if err := tx.validateFindingDuplicate(ctx, finding); err != nil {
			return err
		}
		return tx.persistFinding(ctx, finding, observed)
	})
}

func (s *Store) validateFindingDuplicate(ctx context.Context, finding *store.Finding) error {
	id := finding.ID
	if id == "" {
		id = finding.Fingerprint
	}
	var storedID, storedDuplicate string
	err := s.securityDB().QueryRowContext(ctx,
		`SELECT id, duplicate_of FROM security_findings WHERE namespace = ? AND repository_scan = ? AND fingerprint = ?`,
		finding.Namespace, finding.RepositoryScan, finding.Fingerprint,
	).Scan(&storedID, &storedDuplicate)
	switch {
	case err == nil:
		if finding.DuplicateOf == storedDuplicate {
			return nil
		}
		id = storedID
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	if strings.TrimSpace(finding.DuplicateOf) != finding.DuplicateOf {
		return store.ValidationErrorf("canonical finding ID must not contain surrounding whitespace")
	}
	var hasAliases bool
	if err := s.securityDB().QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM security_findings WHERE namespace = ? AND duplicate_of = ?)`,
		finding.Namespace, id,
	).Scan(&hasAliases); err != nil {
		return err
	}
	if hasAliases {
		return store.ValidationErrorf("finding already has aliases and cannot become an alias via upsert")
	}
	if finding.DuplicateOf == id {
		return store.ValidationErrorf("duplicate finding must have a distinct canonical ID")
	}
	var canonicalRepo, canonicalDuplicate string
	err = s.securityDB().QueryRowContext(ctx,
		`SELECT repository_scan, duplicate_of FROM security_findings WHERE namespace = ? AND id = ?`,
		finding.Namespace, finding.DuplicateOf,
	).Scan(&canonicalRepo, &canonicalDuplicate)
	if errors.Is(err, sql.ErrNoRows) {
		return store.ErrNotFound
	}
	if err != nil {
		return err
	}
	if canonicalRepo != finding.RepositoryScan || canonicalDuplicate != "" {
		return store.ValidationErrorf("canonical finding must belong to the same RepositoryScan and must not be an alias")
	}
	return nil
}

func (s *Store) persistFinding(ctx context.Context, finding *store.Finding, observed bool) error {
	if finding.ID == "" {
		finding.ID = finding.Fingerprint
	}

	evidenceJSON, err := marshalEvidence(finding.Evidence)
	if err != nil {
		return err
	}

	finding.CreatedAt = utcTime(finding.CreatedAt)
	decisionAtProvided := findingUserFinalState(finding.State) && !finding.DecisionAt.IsZero()
	finding.DecisionAt = utcTime(finding.DecisionAt)
	now := s.securityNow()
	if finding.CreatedAt.IsZero() {
		finding.CreatedAt = now
	}
	if !findingUserFinalState(finding.State) {
		finding.DecisionAt = time.Time{}
	}
	finding.UpdatedAt = now

	_, err = s.securityDB().ExecContext(ctx,
		`INSERT INTO security_findings
		 (id, namespace, repository_scan, scan_run_id, slice_id, fingerprint, target_key, title, category, summary, severity, confidence, triage,
			  validation_status, state, decision_at, duplicate_of, file_path, line, commit_sha, root_cause, reproduction, remediation, suggested_action,
		  why_tests_do_not_cover, suggested_regression_test, minimum_fix_scope, evidence_json, validation_json, patch_proposal_id,
		  pr_number, pr_url, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(namespace, repository_scan, fingerprint) DO UPDATE SET
		   scan_run_id = excluded.scan_run_id,
		   slice_id = excluded.slice_id,
		   target_key = CASE WHEN excluded.target_key != '' THEN excluded.target_key ELSE security_findings.target_key END,
		   title = excluded.title,
		   category = excluded.category,
		   summary = excluded.summary,
		   severity = excluded.severity,
		   confidence = excluded.confidence,
		   triage = excluded.triage,
		   validation_status = CASE
		     WHEN ? AND security_findings.state IN ('fixed', 'resolved')
		       AND excluded.state = 'open'
		       THEN excluded.validation_status
		     WHEN ? AND security_findings.scan_run_id != excluded.scan_run_id
		       AND security_findings.validation_status = 'pending'
		       THEN excluded.validation_status
		     WHEN security_findings.validation_status = 'validated'
		       AND excluded.validation_status = 'failed'
		       AND security_findings.scan_run_id != ''
		       AND security_findings.scan_run_id = excluded.scan_run_id
		       AND security_findings.commit_sha != ''
		       AND lower(security_findings.commit_sha) = lower(excluded.commit_sha)
		       AND excluded.validation_json LIKE '%"verification_class":"poc_failed"%'
		       THEN excluded.validation_status
		     WHEN security_findings.validation_status = 'validated'
		       AND excluded.validation_status != 'validated'
		       THEN security_findings.validation_status
		     WHEN excluded.validation_status = 'error'
		       AND security_findings.validation_status IN ('failed', 'skipped')
		       THEN security_findings.validation_status
		     WHEN excluded.validation_status IN ('validated', 'failed', 'skipped', 'pending', 'error')
		       THEN excluded.validation_status
		     WHEN CASE security_findings.validation_status
		       WHEN 'validated' THEN 4
		       WHEN 'failed' THEN 3
		       WHEN 'skipped' THEN 3
		       WHEN 'pending' THEN 2
		       WHEN 'error' THEN 1
		       WHEN 'unvalidated' THEN 1
		       ELSE 0
		     END >= CASE excluded.validation_status
		       WHEN 'validated' THEN 4
		       WHEN 'failed' THEN 3
		       WHEN 'skipped' THEN 3
		       WHEN 'pending' THEN 2
		       WHEN 'error' THEN 1
		       WHEN 'unvalidated' THEN 1
		       ELSE 0
		     END THEN security_findings.validation_status
		     ELSE excluded.validation_status
			   END,
			   state = CASE
			     WHEN excluded.state IN ('dismissed', 'suppressed', 'false_positive')
			       AND (
			         security_findings.state NOT IN ('dismissed', 'suppressed', 'false_positive')
			         OR (
			           ? AND (
			             security_findings.decision_at IS NULL
			             OR excluded.decision_at > security_findings.decision_at
			           )
			         )
			       ) THEN excluded.state
			     WHEN security_findings.state IN ('dismissed', 'suppressed', 'false_positive')
		       THEN security_findings.state
			     WHEN security_findings.state IN ('fixed', 'resolved')
			       AND NOT (? AND excluded.state = 'open')
			       THEN security_findings.state
			     WHEN security_findings.state = 'patch_pending'
		       AND excluded.state = 'open'
		       THEN excluded.state
		     WHEN CASE security_findings.state
		       WHEN 'pr_open' THEN 4
		       WHEN 'patch_ready' THEN 3
		       WHEN 'patch_pending' THEN 2
		       WHEN 'open' THEN 1
		       ELSE 0
		     END >= CASE excluded.state
		       WHEN 'pr_open' THEN 4
		       WHEN 'patch_ready' THEN 3
		       WHEN 'patch_pending' THEN 2
		       WHEN 'open' THEN 1
		       ELSE 0
		     END THEN security_findings.state
		     ELSE excluded.state
		   END,
		   decision_at = CASE
		     WHEN excluded.state IN ('dismissed', 'suppressed', 'false_positive')
			       AND (
			         security_findings.state NOT IN ('dismissed', 'suppressed', 'false_positive')
			         OR (
			           ? AND (
			             security_findings.decision_at IS NULL
			             OR excluded.decision_at > security_findings.decision_at
			           )
			         )
			       ) THEN excluded.decision_at
		     WHEN security_findings.state IN ('dismissed', 'suppressed', 'false_positive')
		       THEN security_findings.decision_at
		     ELSE NULL
		   END,
			   duplicate_of = CASE
			     WHEN excluded.duplicate_of != '' THEN excluded.duplicate_of
			     ELSE security_findings.duplicate_of
			   END,
			   file_path = excluded.file_path,
		   line = excluded.line,
		   commit_sha = excluded.commit_sha,
		   root_cause = excluded.root_cause,
		   reproduction = excluded.reproduction,
		   remediation = excluded.remediation,
		   suggested_action = excluded.suggested_action,
		   why_tests_do_not_cover = excluded.why_tests_do_not_cover,
		   suggested_regression_test = excluded.suggested_regression_test,
		   minimum_fix_scope = excluded.minimum_fix_scope,
		   evidence_json = excluded.evidence_json,
		   validation_json = CASE
		     WHEN ? AND security_findings.state IN ('fixed', 'resolved')
		       AND excluded.state = 'open'
		       THEN excluded.validation_json
		     WHEN ? AND security_findings.scan_run_id != excluded.scan_run_id
		       AND security_findings.validation_status = 'pending'
		       THEN excluded.validation_json
		     WHEN security_findings.validation_status = 'validated'
		       AND excluded.validation_status = 'failed'
		       AND security_findings.scan_run_id != ''
		       AND security_findings.scan_run_id = excluded.scan_run_id
		       AND security_findings.commit_sha != ''
		       AND lower(security_findings.commit_sha) = lower(excluded.commit_sha)
		       AND excluded.validation_json LIKE '%"verification_class":"poc_failed"%'
		       THEN excluded.validation_json
		     WHEN security_findings.validation_status = 'validated'
		       AND excluded.validation_status != 'validated'
		       THEN security_findings.validation_json
		     WHEN excluded.validation_status = 'error'
		       AND security_findings.validation_status IN ('failed', 'skipped')
		       THEN security_findings.validation_json
		     WHEN excluded.validation_status IN ('validated', 'failed', 'skipped', 'pending', 'error')
		       THEN excluded.validation_json
		     WHEN CASE security_findings.validation_status
		       WHEN 'validated' THEN 4
		       WHEN 'failed' THEN 3
		       WHEN 'skipped' THEN 3
		       WHEN 'pending' THEN 2
		       WHEN 'error' THEN 1
		       WHEN 'unvalidated' THEN 1
		       ELSE 0
		     END >= CASE excluded.validation_status
		       WHEN 'validated' THEN 4
		       WHEN 'failed' THEN 3
		       WHEN 'skipped' THEN 3
		       WHEN 'pending' THEN 2
		       WHEN 'error' THEN 1
		       WHEN 'unvalidated' THEN 1
		       ELSE 0
		     END THEN security_findings.validation_json
		     ELSE excluded.validation_json
			   END,
			   patch_proposal_id = CASE
			     WHEN ? AND security_findings.state IN ('fixed', 'resolved')
			       AND excluded.state = 'open'
		       THEN excluded.patch_proposal_id
		     WHEN excluded.patch_proposal_id IS NOT NULL AND excluded.patch_proposal_id != '' THEN excluded.patch_proposal_id
		     ELSE security_findings.patch_proposal_id
			   END,
			   pr_number = CASE
			     WHEN ? AND security_findings.state IN ('fixed', 'resolved')
			       AND excluded.state = 'open'
		       THEN excluded.pr_number
		     ELSE COALESCE(excluded.pr_number, security_findings.pr_number)
			   END,
			   pr_url = CASE
			     WHEN ? AND security_findings.state IN ('fixed', 'resolved')
			       AND excluded.state = 'open'
		       THEN excluded.pr_url
		     WHEN excluded.pr_url IS NOT NULL AND excluded.pr_url != '' THEN excluded.pr_url
		     ELSE security_findings.pr_url
		   END,
		   updated_at = excluded.updated_at`,
		finding.ID, finding.Namespace, finding.RepositoryScan, finding.ScanRunID, finding.SliceID, finding.Fingerprint, finding.TargetKey,
		finding.Title, finding.Category, finding.Summary, finding.Severity, finding.Confidence, finding.Triage,
		finding.ValidationStatus, finding.State, nullableTime(&finding.DecisionAt), finding.DuplicateOf, finding.FilePath, finding.Line, finding.CommitSHA, finding.RootCause,
		finding.Reproduction, finding.Remediation, finding.SuggestedAction, finding.WhyTestsDoNotAlreadyCoverThis,
		finding.SuggestedRegressionTest, finding.MinimumFixScope, evidenceJSON, finding.ValidationJSON, finding.PatchProposalID,
		finding.PRNumber, finding.PRURL, finding.CreatedAt, finding.UpdatedAt, observed, observed, decisionAtProvided, observed, decisionAtProvided, observed, observed, observed, observed, observed,
	)
	return err
}

func scanFinding(scanner interface {
	Scan(dest ...any) error
}) (*store.Finding, error) {
	var (
		finding       store.Finding
		evidenceJSON  string
		decisionAtSQL sql.NullTime
	)
	err := scanner.Scan(
		&finding.ID, &finding.Namespace, &finding.RepositoryScan, &finding.ScanRunID, &finding.SliceID, &finding.Fingerprint, &finding.TargetKey,
		&finding.Title, &finding.Category, &finding.Summary, &finding.Severity, &finding.Confidence, &finding.Triage,
		&finding.ValidationStatus, &finding.State, &decisionAtSQL, &finding.DuplicateOf, &finding.FilePath, &finding.Line, &finding.CommitSHA, &finding.RootCause,
		&finding.Reproduction, &finding.Remediation, &finding.SuggestedAction, &finding.WhyTestsDoNotAlreadyCoverThis,
		&finding.SuggestedRegressionTest, &finding.MinimumFixScope, &evidenceJSON, &finding.ValidationJSON, &finding.PatchProposalID,
		&finding.PRNumber, &finding.PRURL, &finding.CreatedAt, &finding.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	if decisionAtSQL.Valid {
		finding.DecisionAt = decisionAtSQL.Time.UTC()
	}
	finding.Evidence, err = unmarshalEvidence(evidenceJSON)
	if err != nil {
		return nil, err
	}
	return &finding, nil
}

func (s *Store) GetFinding(ctx context.Context, namespace, id string) (*store.Finding, error) {
	row := s.securityDB().QueryRowContext(ctx,
		`SELECT id, namespace, repository_scan, scan_run_id, slice_id, fingerprint, target_key, title, category, summary, severity,
		        confidence, triage, validation_status, state, decision_at, duplicate_of, file_path, line, commit_sha, root_cause, reproduction,
		        remediation, suggested_action, why_tests_do_not_cover, suggested_regression_test, minimum_fix_scope,
		        evidence_json, validation_json, patch_proposal_id, pr_number, pr_url, created_at, updated_at
		 FROM security_findings
		 WHERE namespace = ? AND id = ?`,
		namespace, id,
	)
	finding, err := scanFinding(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return finding, nil
}

func (s *Store) ListFindings(ctx context.Context, filter store.FindingFilter) ([]store.Finding, string, error) {
	offset, err := parseOffsetCursor(filter.Cursor)
	if err != nil {
		return nil, "", err
	}
	if filter.Limit <= 0 {
		filter.Limit = 50
	}

	query := strings.Builder{}
	query.WriteString(`SELECT id, namespace, repository_scan, scan_run_id, slice_id, fingerprint, target_key, title, category, summary, severity,
		confidence, triage, validation_status, state, decision_at, duplicate_of, file_path, line, commit_sha, root_cause, reproduction,
		remediation, suggested_action, why_tests_do_not_cover, suggested_regression_test, minimum_fix_scope,
		evidence_json, validation_json, patch_proposal_id, pr_number, pr_url, created_at, updated_at
		FROM security_findings WHERE namespace = ?`)
	args := []any{filter.Namespace}

	if filter.RepositoryScan != "" {
		query.WriteString(` AND repository_scan = ?`)
		args = append(args, filter.RepositoryScan)
	}
	if filter.ScanRunID != "" {
		query.WriteString(` AND scan_run_id = ?`)
		args = append(args, filter.ScanRunID)
	}
	if filter.SliceID != "" {
		query.WriteString(` AND slice_id = ?`)
		args = append(args, filter.SliceID)
	}
	if filter.Category != "" {
		query.WriteString(` AND category = ?`)
		args = append(args, filter.Category)
	}
	if filter.Severity != "" {
		query.WriteString(` AND severity = ?`)
		args = append(args, filter.Severity)
	}
	if filter.ValidationStatus != "" {
		query.WriteString(` AND validation_status = ?`)
		args = append(args, filter.ValidationStatus)
	}
	if filter.State != "" {
		query.WriteString(` AND state = ?`)
		args = append(args, filter.State)
	}
	if filter.FilePath != "" {
		query.WriteString(` AND file_path = ?`)
		args = append(args, filter.FilePath)
	}
	if !filter.IncludeDuplicates {
		query.WriteString(` AND duplicate_of = ''`)
	}

	if filter.Recommended {
		query.WriteString(` AND validation_status != 'failed' AND state NOT IN ('dismissed', 'suppressed', 'false_positive', 'fixed', 'resolved')`)
		query.WriteString(` ORDER BY
			CASE severity
				WHEN 'critical' THEN 4
				WHEN 'high' THEN 3
				WHEN 'medium' THEN 2
				WHEN 'low' THEN 1
				ELSE 0
			END DESC,
			CASE validation_status
				WHEN 'validated' THEN 3
				WHEN 'unvalidated' THEN 2
				WHEN 'skipped' THEN 1
				ELSE 0
			END DESC,
			CASE confidence
				WHEN 'high' THEN 3
				WHEN 'medium' THEN 2
				WHEN 'low' THEN 1
				ELSE 0
			END DESC,
			updated_at DESC, id DESC`)
	} else {
		query.WriteString(` ORDER BY updated_at DESC, id DESC`)
	}

	query.WriteString(` LIMIT ? OFFSET ?`)
	args = append(args, filter.Limit, offset)

	rows, err := s.securityDB().QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close() //nolint:errcheck

	var findings []store.Finding
	for rows.Next() {
		finding, err := scanFinding(rows)
		if err != nil {
			return nil, "", err
		}
		findings = append(findings, *finding)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}

	return findings, nextOffsetCursor(offset, len(findings), filter.Limit), nil
}

func (s *Store) GetFindingCounts(ctx context.Context, namespace, repositoryScan string) (store.FindingCounts, error) {
	row := s.securityDB().QueryRowContext(ctx,
		`SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN severity = 'critical' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN severity = 'high' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN severity = 'medium' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN severity = 'low' THEN 1 ELSE 0 END), 0)
		FROM security_findings
			WHERE namespace = ? AND repository_scan = ? AND duplicate_of = '' AND state IN ('open', 'patch_pending', 'patch_ready', 'pr_open')`,
		namespace, repositoryScan,
	)
	var counts store.FindingCounts
	if err := row.Scan(&counts.Total, &counts.Critical, &counts.High, &counts.Medium, &counts.Low); err != nil {
		return store.FindingCounts{}, err
	}
	return counts, nil
}

func (s *Store) UpdateFindingState(ctx context.Context, namespace, id, state string) error {
	return writeOperationErr(ctx, s, "UpdateFindingState", func(ctx context.Context) error {
		return s.securityWriteStore(ctx).withSecurityTransaction(ctx, func(tx *Store) error {
			return tx.updateFindingStateWrite(ctx, namespace, id, state)
		})
	})
}

func (s *Store) updateFindingStateWrite(ctx context.Context, namespace, id, state string) error {
	now := time.Now().UTC()
	res, err := s.securityDB().ExecContext(ctx,
		`WITH RECURSIVE canonical(id, duplicate_of, repository_scan) AS (
			SELECT id, duplicate_of, repository_scan FROM security_findings WHERE namespace = ? AND id = ?
			UNION
			SELECT finding.id, finding.duplicate_of, finding.repository_scan
			  FROM security_findings finding
			  JOIN canonical parent ON finding.id = parent.duplicate_of AND finding.repository_scan = parent.repository_scan
			 WHERE finding.namespace = ?
		)
		UPDATE security_findings
		 SET state = ?,
		     decision_at = CASE WHEN ? IN ('dismissed', 'suppressed', 'false_positive') THEN ? ELSE NULL END,
		     updated_at = ?
		 WHERE namespace = ? AND id = (SELECT id FROM canonical WHERE duplicate_of = '' LIMIT 1)`,
		namespace, id, namespace, state, state, now, now, namespace,
	)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 0 {
		return nil
	}
	var exists int
	err = s.securityDB().QueryRowContext(ctx,
		`SELECT 1 FROM security_findings WHERE namespace = ? AND id = ?`, namespace, id,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return store.ErrNotFound
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: finding alias chain has no canonical finding", store.ErrConflict)
}

func (s *Store) ResolveFindingIfCurrent(ctx context.Context, namespace, id, scanRunID string, prNumber int) (bool, error) {
	return writeOperation(ctx, s, "ResolveFindingIfCurrent", nil, func(ctx context.Context) (bool, error) {
		return s.securityWriteStore(ctx).resolveFindingIfCurrentWrite(ctx, namespace, id, scanRunID, prNumber)
	})
}

func (s *Store) resolveFindingIfCurrentWrite(ctx context.Context, namespace, id, scanRunID string, prNumber int) (bool, error) {
	now := time.Now().UTC()
	res, err := s.securityDB().ExecContext(ctx,
		`UPDATE security_findings
		 SET state = 'resolved', decision_at = NULL, updated_at = ?
		 WHERE namespace = ? AND id = ? AND scan_run_id = ? AND pr_number = ? AND state = 'pr_open' AND duplicate_of = ''`,
		now, namespace, id, scanRunID, prNumber,
	)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 1, nil
}

func (s *Store) ProjectFindingPatchIfCurrent(ctx context.Context, namespace, id string, projection store.FindingPatchProjection) (bool, error) {
	return writeOperation(ctx, s, "ProjectFindingPatchIfCurrent", nil, func(ctx context.Context) (bool, error) {
		return s.securityWriteStore(ctx).projectFindingPatchIfCurrentWrite(ctx, namespace, id, projection)
	})
}

func (s *Store) projectFindingPatchIfCurrentWrite(ctx context.Context, namespace, id string, projection store.FindingPatchProjection) (bool, error) {
	if strings.TrimSpace(namespace) == "" || strings.TrimSpace(id) == "" || strings.TrimSpace(projection.PatchProposalID) == "" {
		return false, store.ValidationErrorf("finding namespace, ID, and patch proposal ID are required")
	}
	rank := findingWorkflowStateRank(projection.State)
	if rank == 0 {
		return false, store.ValidationErrorf("finding patch state %q is not a workflow state", projection.State)
	}
	res, err := s.securityDB().ExecContext(ctx,
		`UPDATE security_findings
		 SET patch_proposal_id = ?,
		     state = CASE
		       WHEN state IN ('dismissed', 'suppressed', 'false_positive', 'fixed', 'resolved') THEN state
		       WHEN state = 'patch_pending' AND ? = 'open' THEN ?
		       WHEN CASE state WHEN 'pr_open' THEN 4 WHEN 'patch_ready' THEN 3 WHEN 'patch_pending' THEN 2 WHEN 'open' THEN 1 ELSE 0 END >= ? THEN state
		       ELSE ?
		     END,
		     pr_number = COALESCE(?, pr_number),
		     pr_url = CASE WHEN ? != '' THEN ? ELSE pr_url END,
		     updated_at = ?
		 WHERE namespace = ? AND id = ? AND duplicate_of = ''
		   AND (patch_proposal_id = ? OR (patch_proposal_id = '' AND ? != '' AND scan_run_id = ?))`,
		projection.PatchProposalID, projection.State, projection.State, rank, projection.State,
		projection.PRNumber, projection.PRURL, projection.PRURL, s.securityNow(),
		namespace, id, projection.PatchProposalID, projection.ScanRunID, projection.ScanRunID,
	)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 1, nil
}

func findingWorkflowStateRank(state string) int {
	switch state {
	case "pr_open":
		return 4
	case "patch_ready":
		return 3
	case "patch_pending":
		return 2
	case "open":
		return 1
	default:
		return 0
	}
}

func findingUserFinalState(state string) bool {
	switch strings.TrimSpace(state) {
	case "dismissed", "suppressed", "false_positive":
		return true
	default:
		return false
	}
}

func (s *Store) MarkFindingDuplicate(ctx context.Context, namespace, id, canonicalID string) error {
	return writeOperationErr(ctx, s, "MarkFindingDuplicate", func(ctx context.Context) error {
		return s.securityWriteStore(ctx).markFindingDuplicateWrite(ctx, namespace, id, canonicalID)
	})
}

func (s *Store) markFindingDuplicateWrite(ctx context.Context, namespace, id, canonicalID string) error {
	if strings.TrimSpace(namespace) == "" || strings.TrimSpace(id) == "" || strings.TrimSpace(canonicalID) == "" || id == canonicalID {
		return store.ValidationErrorf("duplicate finding namespace, ID, and distinct canonical ID are required")
	}
	if strings.TrimSpace(canonicalID) != canonicalID {
		return store.ValidationErrorf("canonical finding ID must not contain surrounding whitespace")
	}
	return s.withSecurityTransaction(ctx, func(tx *Store) error {
		return tx.markFindingDuplicate(ctx, namespace, id, canonicalID)
	})
}

func (s *Store) markFindingDuplicate(ctx context.Context, namespace, id, canonicalID string) error {
	var sourceRepo, sourceState, canonicalRepo, canonicalDuplicate, canonicalState string
	var sourceDecision, canonicalDecision sql.NullTime
	if err := s.securityDB().QueryRowContext(ctx, `SELECT repository_scan, state, decision_at FROM security_findings WHERE namespace = ? AND id = ?`, namespace, id).Scan(&sourceRepo, &sourceState, &sourceDecision); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		return err
	}
	if err := s.securityDB().QueryRowContext(ctx, `SELECT repository_scan, duplicate_of, state, decision_at FROM security_findings WHERE namespace = ? AND id = ?`, namespace, canonicalID).Scan(&canonicalRepo, &canonicalDuplicate, &canonicalState, &canonicalDecision); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.ErrNotFound
		}
		return err
	}
	if sourceRepo != canonicalRepo || canonicalDuplicate != "" {
		return store.ValidationErrorf("duplicate and canonical findings must share a repository scan and the canonical finding cannot be an alias")
	}
	newerSourceDecision := sourceDecision.Valid && (!canonicalDecision.Valid || sourceDecision.Time.After(canonicalDecision.Time))
	if findingUserFinalState(sourceState) && (!findingUserFinalState(canonicalState) || newerSourceDecision) {
		if _, err := s.securityDB().ExecContext(ctx,
			`UPDATE security_findings SET state = ?, decision_at = ?, updated_at = ? WHERE namespace = ? AND id = ?`,
			sourceState, sourceDecision, s.securityNow(), namespace, canonicalID,
		); err != nil {
			return err
		}
	}
	if _, err := s.securityDB().ExecContext(ctx, `WITH RECURSIVE descendants(id) AS (
		SELECT id FROM security_findings
		 WHERE namespace = ? AND repository_scan = ? AND duplicate_of = ?
		UNION
		SELECT finding.id FROM security_findings finding
		 JOIN descendants parent ON finding.duplicate_of = parent.id
		 WHERE finding.namespace = ? AND finding.repository_scan = ?
	)
	UPDATE security_findings
	 SET duplicate_of = ?, updated_at = ?
	 WHERE namespace = ? AND repository_scan = ? AND id IN (SELECT id FROM descendants)`,
		namespace, sourceRepo, id, namespace, sourceRepo, canonicalID, s.securityNow(), namespace, sourceRepo); err != nil {
		return err
	}
	if _, err := s.securityDB().ExecContext(ctx, `UPDATE security_findings SET duplicate_of = ?, updated_at = ? WHERE namespace = ? AND id = ?`, canonicalID, s.securityNow(), namespace, id); err != nil {
		return err
	}
	return nil
}

func (s *Store) CreatePatchProposal(ctx context.Context, proposal *store.PatchProposal) error {
	_, err := writeOperationInto(ctx, s, "CreatePatchProposal", nil, proposal, func(ctx context.Context) (noResult, error) {
		return noResult{}, s.securityWriteStore(ctx).createPatchProposalWrite(ctx, proposal)
	})
	return err
}

func (s *Store) createPatchProposalWrite(ctx context.Context, proposal *store.PatchProposal) error {
	if proposal.PublicationEvidence != nil {
		return store.ValidationErrorf("patch proposal publication evidence must be bound with BindPatchProposalPublicationEvidence")
	}
	proposal.CreatedAt = utcTime(proposal.CreatedAt)
	now := time.Now().UTC()
	if proposal.CreatedAt.IsZero() {
		proposal.CreatedAt = now
	}
	proposal.UpdatedAt = now

	_, err := s.securityDB().ExecContext(ctx,
		`INSERT INTO security_patch_proposals
		 (id, namespace, repository_scan, finding_id, task_name, branch, diff_artifact, summary_artifact, status, reason, pr_number, pr_url, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		proposal.ID, proposal.Namespace, proposal.RepositoryScan, proposal.FindingID, proposal.TaskName, proposal.Branch,
		proposal.DiffArtifact, proposal.SummaryArtifact, proposal.Status, proposal.Reason, proposal.PRNumber, proposal.PRURL, proposal.CreatedAt, proposal.UpdatedAt,
	)
	return uniqueConflict(err)
}

func (s *Store) BindPatchProposalPublicationEvidence(ctx context.Context, proposal *store.PatchProposal) error {
	_, err := writeOperationInto(ctx, s, "BindPatchProposalPublicationEvidence", nil, proposal, func(ctx context.Context) (noResult, error) {
		return noResult{}, s.securityWriteStore(ctx).bindPatchProposalPublicationEvidenceWrite(ctx, proposal)
	})
	return err
}

func (s *Store) bindPatchProposalPublicationEvidenceWrite(ctx context.Context, proposal *store.PatchProposal) error {
	evidenceJSON, err := validatePatchProposalPublicationBinding(proposal)
	if err != nil {
		return err
	}
	tx, err := s.beginTx(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	existing, existingEvidenceJSON, err := getPatchProposalPublicationBinding(ctx, tx, proposal.Namespace, proposal.ID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(existingEvidenceJSON) != "" {
		if samePatchProposalPublicationBinding(existing, proposal, existingEvidenceJSON, evidenceJSON) {
			proposal.CreatedAt = existing.CreatedAt
			proposal.UpdatedAt = existing.UpdatedAt
			return nil
		}
		return fmt.Errorf("%w: patch proposal %s/%s publication evidence already differs", store.ErrConflict, proposal.Namespace, proposal.ID)
	}

	now := time.Now().UTC()
	result, err := tx.ExecContext(ctx,
		`UPDATE security_patch_proposals
		 SET branch = ?, diff_artifact = ?, summary_artifact = ?, status = ?, reason = ?, pr_number = ?, pr_url = ?,
		     publication_evidence_json = ?, updated_at = ?
		 WHERE namespace = ? AND id = ? AND publication_evidence_json = ''`,
		proposal.Branch, proposal.DiffArtifact, proposal.SummaryArtifact, proposal.Status, proposal.Reason, proposal.PRNumber, proposal.PRURL,
		evidenceJSON, now, proposal.Namespace, proposal.ID,
	)
	if err != nil {
		return err
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if updated != 1 {
		return fmt.Errorf("%w: patch proposal %s/%s publication evidence changed concurrently", store.ErrConflict, proposal.Namespace, proposal.ID)
	}
	if err := tx.Commit(); err != nil {
		fresh, freshEvidenceJSON, getErr := getPatchProposalPublicationBinding(ctx, s.securityDB(), proposal.Namespace, proposal.ID)
		if getErr == nil && samePatchProposalPublicationBinding(fresh, proposal, freshEvidenceJSON, evidenceJSON) {
			proposal.CreatedAt = fresh.CreatedAt
			proposal.UpdatedAt = fresh.UpdatedAt
			return nil
		}
		return err
	}
	proposal.CreatedAt = existing.CreatedAt
	proposal.UpdatedAt = now
	return nil
}

type patchProposalPublicationBindingScanner interface {
	Scan(dest ...any) error
}

func getPatchProposalPublicationBinding(
	ctx context.Context,
	queryer interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	},
	namespace string,
	id string,
) (store.PatchProposal, string, error) {
	row := queryer.QueryRowContext(ctx,
		`SELECT namespace, id, task_name, branch, diff_artifact, summary_artifact, status, reason, pr_number, pr_url,
		        publication_evidence_json, created_at, updated_at
		 FROM security_patch_proposals WHERE namespace = ? AND id = ?`,
		namespace, id,
	)
	return scanPatchProposalPublicationBinding(row)
}

func scanPatchProposalPublicationBinding(scanner patchProposalPublicationBindingScanner) (store.PatchProposal, string, error) {
	var proposal store.PatchProposal
	var evidenceJSON string
	if err := scanner.Scan(
		&proposal.Namespace, &proposal.ID, &proposal.TaskName, &proposal.Branch, &proposal.DiffArtifact, &proposal.SummaryArtifact,
		&proposal.Status, &proposal.Reason, &proposal.PRNumber, &proposal.PRURL, &evidenceJSON, &proposal.CreatedAt, &proposal.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.PatchProposal{}, "", store.ErrNotFound
		}
		return store.PatchProposal{}, "", err
	}
	if strings.TrimSpace(evidenceJSON) != "" {
		var evidence store.PatchPublicationEvidence
		if err := json.Unmarshal([]byte(evidenceJSON), &evidence); err != nil {
			return store.PatchProposal{}, "", fmt.Errorf("decode patch publication evidence: %w", err)
		}
		proposal.PublicationEvidence = &evidence
	}
	return proposal, evidenceJSON, nil
}

//nolint:gocyclo // The immutable evidence validator intentionally keeps every cross-field policy check in one fail-closed path.
func validatePatchProposalPublicationBinding(proposal *store.PatchProposal) (string, error) {
	if proposal == nil || strings.TrimSpace(proposal.Namespace) == "" || strings.TrimSpace(proposal.ID) == "" {
		return "", store.ValidationErrorf("patch proposal namespace and ID are required")
	}
	if proposal.PublicationEvidence == nil {
		return "", store.ValidationErrorf("patch proposal publication evidence is required")
	}
	if proposal.Status != securityPatchProposalStatusPROpened || proposal.PRNumber == nil || *proposal.PRNumber < 1 || strings.TrimSpace(proposal.PRURL) == "" {
		return "", store.ValidationErrorf("patch proposal publication projections are incomplete")
	}
	evidence := proposal.PublicationEvidence
	if err := store.ValidateControlIdentifier("patch publication ID", evidence.PublicationID); err != nil {
		return "", err
	}
	if err := store.ValidateCanonicalDigest("patch publication artifact digest", evidence.ArtifactDigest); err != nil {
		return "", err
	}
	for field, value := range map[string]string{
		"source repository ID":  evidence.SourceRepositoryID,
		"target repository ID":  evidence.TargetRepositoryID,
		"PR base repository ID": evidence.PRIntent.BaseRepositoryID,
		"PR head repository ID": evidence.PRIntent.HeadRepositoryID,
		"PR forge ID":           evidence.PRReceipt.ForgeID,
		"PR URL":                evidence.PRReceipt.URL,
	} {
		if strings.TrimSpace(value) == "" {
			return "", store.ValidationErrorf("patch publication %s is required", field)
		}
	}
	for field, value := range map[string]string{
		"source ref":           evidence.SourceRef,
		"source baseline SHA":  evidence.SourceBaselineSHA,
		"expected commit SHA":  evidence.ExpectedCommitSHA,
		"verified remote SHA":  evidence.VerifiedRemoteSHA,
		"PR expected head SHA": evidence.PRIntent.ExpectedHeadSHA,
		"PR receipt head SHA":  evidence.PRReceipt.HeadSHA,
	} {
		if err := store.ValidateGitObjectID("patch publication "+field, value); err != nil {
			return "", err
		}
	}
	for _, ref := range []string{evidence.TargetRef, evidence.PRIntent.BaseRef, evidence.PRIntent.HeadRef} {
		if err := store.ValidateFullBranchRef(ref); err != nil {
			return "", err
		}
	}
	if evidence.PRIntent.PublicationGeneration < 1 {
		return "", store.ValidationErrorf("patch publication generation must be at least 1")
	}
	if err := store.ValidateCanonicalDigest("patch PR intent key", evidence.PRReceipt.IntentKey); err != nil {
		return "", err
	}
	if evidence.PRReceipt.State != "Open" {
		return "", store.ValidationErrorf("patch pull request must be open")
	}
	if evidence.PRReceipt.Number < 1 || evidence.PRReceipt.Number != *proposal.PRNumber {
		return "", store.ValidationErrorf("patch pull request number does not match its projection")
	}
	if evidence.TargetRepositoryID != evidence.PRIntent.HeadRepositoryID ||
		evidence.SourceRef != evidence.SourceBaselineSHA ||
		evidence.TargetRef != evidence.PRIntent.HeadRef ||
		evidence.ExpectedCommitSHA != evidence.VerifiedRemoteSHA ||
		evidence.ExpectedCommitSHA != evidence.PRIntent.ExpectedHeadSHA ||
		evidence.ExpectedCommitSHA != evidence.PRReceipt.HeadSHA ||
		strings.TrimPrefix(evidence.TargetRef, "refs/heads/") != strings.TrimSpace(proposal.Branch) ||
		evidence.PRReceipt.URL != strings.TrimSpace(proposal.PRURL) {
		return "", store.ValidationErrorf("patch publication evidence does not match its exact projections")
	}
	data, err := json.Marshal(evidence)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func samePatchProposalPublicationBinding(existing store.PatchProposal, desired *store.PatchProposal, existingEvidenceJSON, desiredEvidenceJSON string) bool {
	if desired == nil || existing.Branch != desired.Branch || existing.DiffArtifact != desired.DiffArtifact ||
		existing.SummaryArtifact != desired.SummaryArtifact || existing.Status != desired.Status ||
		existing.Reason != desired.Reason ||
		existing.PRURL != desired.PRURL || !reflect.DeepEqual(existing.PRNumber, desired.PRNumber) {
		return false
	}
	var existingEvidence, desiredEvidence store.PatchPublicationEvidence
	if err := json.Unmarshal([]byte(existingEvidenceJSON), &existingEvidence); err != nil {
		return false
	}
	if err := json.Unmarshal([]byte(desiredEvidenceJSON), &desiredEvidence); err != nil {
		return false
	}
	return reflect.DeepEqual(existingEvidence, desiredEvidence)
}

func (s *Store) UpdatePatchProposal(ctx context.Context, proposal *store.PatchProposal) error {
	_, err := writeOperationInto(ctx, s, "UpdatePatchProposal", nil, proposal, func(ctx context.Context) (noResult, error) {
		return noResult{}, s.securityWriteStore(ctx).updatePatchProposalWrite(ctx, proposal)
	})
	return err
}

func (s *Store) updatePatchProposalWrite(ctx context.Context, proposal *store.PatchProposal) error {
	if proposal == nil || strings.TrimSpace(proposal.Namespace) == "" || strings.TrimSpace(proposal.ID) == "" {
		return store.ValidationErrorf("patch proposal namespace and ID are required")
	}
	if proposal.PublicationEvidence != nil {
		return store.ValidationErrorf("patch proposal publication evidence must be bound with BindPatchProposalPublicationEvidence")
	}
	now := time.Now().UTC()
	var current *store.PatchProposal
	if err := s.withSecurityTransaction(ctx, func(tx *Store) error {
		result, err := tx.securityDB().ExecContext(ctx,
			`UPDATE security_patch_proposals
			 SET task_name = ?, branch = ?, diff_artifact = ?, summary_artifact = ?, status = ?, reason = ?, pr_number = ?, pr_url = ?, updated_at = ?
			 WHERE namespace = ? AND id = ? AND publication_evidence_json = ''`,
			proposal.TaskName, proposal.Branch, proposal.DiffArtifact, proposal.SummaryArtifact, proposal.Status, proposal.Reason, proposal.PRNumber,
			proposal.PRURL, now, proposal.Namespace, proposal.ID,
		)
		if err != nil {
			return err
		}
		updated, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if updated == 1 {
			return nil
		}
		existing, evidenceJSON, err := getPatchProposalPublicationBinding(ctx, tx.securityDB(), proposal.Namespace, proposal.ID)
		if err != nil {
			return err
		}
		if strings.TrimSpace(evidenceJSON) == "" {
			return fmt.Errorf("%w: patch proposal %s/%s changed concurrently", store.ErrConflict, proposal.Namespace, proposal.ID)
		}
		if existing.TaskName == proposal.TaskName && existing.Branch == proposal.Branch &&
			existing.DiffArtifact == proposal.DiffArtifact && existing.SummaryArtifact == proposal.SummaryArtifact &&
			existing.Status == proposal.Status && existing.Reason == proposal.Reason &&
			existing.PRURL == proposal.PRURL && reflect.DeepEqual(existing.PRNumber, proposal.PRNumber) {
			current = &existing
			return nil
		}
		return fmt.Errorf("%w: patch proposal %s/%s publication projections are immutable", store.ErrConflict, proposal.Namespace, proposal.ID)
	}); err != nil {
		return err
	}
	if current != nil {
		proposal.CreatedAt = current.CreatedAt
		proposal.UpdatedAt = current.UpdatedAt
		return nil
	}
	proposal.UpdatedAt = now
	return nil
}

func (s *Store) ListPatchProposals(ctx context.Context, namespace, findingID string) ([]store.PatchProposal, error) {
	var proposals []store.PatchProposal
	err := s.securityReadSnapshot(ctx, func(q securityDB) error {
		var err error
		proposals, err = listPatchProposals(ctx, q, namespace, findingID)
		return err
	})
	return proposals, err
}

func listPatchProposals(ctx context.Context, q securityDB, namespace, findingID string) ([]store.PatchProposal, error) {
	canonicalID := findingID
	var duplicateOf string
	if err := q.QueryRowContext(ctx, `SELECT duplicate_of FROM security_findings WHERE namespace = ? AND id = ?`, namespace, findingID).Scan(&duplicateOf); err == nil {
		if strings.TrimSpace(duplicateOf) != "" {
			canonicalID = duplicateOf
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	rows, err := q.QueryContext(ctx,
		`SELECT id, namespace, repository_scan, finding_id, task_name, branch, diff_artifact, summary_artifact,
		        status, reason, pr_number, pr_url, publication_evidence_json, created_at, updated_at
		 FROM security_patch_proposals
		 WHERE namespace = ? AND (
		   finding_id = ? OR finding_id IN (
		     SELECT id FROM security_findings WHERE namespace = ? AND duplicate_of = ?
		   )
		 )
		 ORDER BY created_at DESC, id DESC`,
		namespace, canonicalID, namespace, canonicalID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck

	var proposals []store.PatchProposal
	for rows.Next() {
		var proposal store.PatchProposal
		var evidenceJSON string
		if err := rows.Scan(
			&proposal.ID, &proposal.Namespace, &proposal.RepositoryScan, &proposal.FindingID, &proposal.TaskName, &proposal.Branch,
			&proposal.DiffArtifact, &proposal.SummaryArtifact, &proposal.Status, &proposal.Reason, &proposal.PRNumber, &proposal.PRURL,
			&evidenceJSON, &proposal.CreatedAt, &proposal.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if strings.TrimSpace(evidenceJSON) != "" {
			var evidence store.PatchPublicationEvidence
			if err := json.Unmarshal([]byte(evidenceJSON), &evidence); err != nil {
				return nil, fmt.Errorf("decode patch publication evidence: %w", err)
			}
			proposal.PublicationEvidence = &evidence
		}
		proposals = append(proposals, proposal)
	}
	return proposals, rows.Err()
}

func (s *Store) CreateDroppedFinding(ctx context.Context, dropped *store.DroppedFinding) error {
	_, err := writeOperationInto(ctx, s, "CreateDroppedFinding", nil, dropped, func(ctx context.Context) (noResult, error) {
		return noResult{}, s.securityWriteStore(ctx).createDroppedFindingWrite(ctx, dropped)
	})
	return err
}

func (s *Store) createDroppedFindingWrite(ctx context.Context, dropped *store.DroppedFinding) error {
	if dropped.ID == "" {
		dropped.ID = "drop_" + shortStoreHash(strings.Join([]string{
			dropped.Namespace,
			dropped.RepositoryScan,
			dropped.ScanRunID,
			dropped.TaskName,
			dropped.SliceID,
			dropped.Reason,
			dropped.SampleJSON,
			s.securityNow().Format(time.RFC3339Nano),
		}, "|"))
	}
	dropped.CreatedAt = utcTime(dropped.CreatedAt)
	if dropped.CreatedAt.IsZero() {
		dropped.CreatedAt = s.securityNow()
	}
	_, err := s.securityDB().ExecContext(ctx,
		`INSERT OR IGNORE INTO security_dropped_findings
		 (id, namespace, repository_scan, scan_run_id, task_name, slice_id, reason, layer, sample_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		dropped.ID, dropped.Namespace, dropped.RepositoryScan, dropped.ScanRunID, dropped.TaskName,
		dropped.SliceID, dropped.Reason, dropped.Layer, dropped.SampleJSON, dropped.CreatedAt,
	)
	return uniqueConflict(err)
}

func (s *Store) ListDroppedFindings(ctx context.Context, filter store.DroppedFindingFilter) ([]store.DroppedFinding, string, error) {
	offset, err := parseOffsetCursor(filter.Cursor)
	if err != nil {
		return nil, "", err
	}
	if filter.Limit <= 0 {
		filter.Limit = 50
	}

	query := strings.Builder{}
	query.WriteString(`SELECT id, namespace, repository_scan, scan_run_id, task_name, slice_id, reason, layer, sample_json, created_at
		FROM security_dropped_findings WHERE namespace = ?`)
	args := []any{filter.Namespace}
	if filter.RepositoryScan != "" {
		query.WriteString(` AND repository_scan = ?`)
		args = append(args, filter.RepositoryScan)
	}
	if filter.ScanRunID != "" {
		query.WriteString(` AND scan_run_id = ?`)
		args = append(args, filter.ScanRunID)
	}
	if filter.SliceID != "" {
		query.WriteString(` AND slice_id = ?`)
		args = append(args, filter.SliceID)
	}
	if filter.Layer != "" {
		query.WriteString(` AND layer = ?`)
		args = append(args, filter.Layer)
	}
	if filter.Reason != "" {
		query.WriteString(` AND reason = ?`)
		args = append(args, filter.Reason)
	}
	if filter.ReasonContains != "" {
		query.WriteString(` AND ` + containsSQL("reason"))
		args = append(args, foldASCII(filter.ReasonContains))
	}
	query.WriteString(` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`)
	args = append(args, filter.Limit, offset)

	rows, err := s.securityDB().QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close() //nolint:errcheck

	var dropped []store.DroppedFinding
	for rows.Next() {
		var item store.DroppedFinding
		if err := rows.Scan(
			&item.ID, &item.Namespace, &item.RepositoryScan, &item.ScanRunID, &item.TaskName,
			&item.SliceID, &item.Reason, &item.Layer, &item.SampleJSON, &item.CreatedAt,
		); err != nil {
			return nil, "", err
		}
		dropped = append(dropped, item)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	return dropped, nextOffsetCursor(offset, len(dropped), filter.Limit), nil
}
