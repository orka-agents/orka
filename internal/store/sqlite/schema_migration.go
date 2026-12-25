package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	schema149 = "ed423eaa2f45dedb1bd935dff5840016ea0d5976709a2ffecc9d2efb6a9d5ff7"
	schema150 = "66de67c84e6cf135ea10f5aa98ebb0a65eb920f2742be8c0bd27c5d651167df8"
	schema162 = "b8ddc48210dbf5cce95a315cff79b2bad966a97e299e396f5574040e0732f6d7"
	schema166 = "1bf39f576acdc853d6512b62e0c526734fdf4e8a972dc1435b881b609f9a0c36"
	schema167 = "01af383a41304d65579d5221976bf479c7e8561a4ec363ba41dcb5f4d571af6c"
	schema168 = "b7af032523fa2f524c19ceb897fc1807e6850a8c43fa6e0779d059f11fe2c133"
	schema169 = "4756d67c9c3850bd87286c81f4398f245163f5edb038cba38e0269d347dd09e2"
	schema170 = "7d46e41ac2bf6265fa94eeaed0c70f221d407213580bec9a267bd45ee5419bf7"
	schema171 = "bb9e3ee12fe041e1bf1dced0c0f61f49b4525ea04825d2806a9f544fbb432ac2"
	schema172 = "8d812a8681fbf1d0139be0d700ed3722d725b5bf787576c1cf002b39fa6c402e"
	schema173 = "44db6c191e5b2d8c2570a251762e50e89231b2e61ad7a5f40a42d6d5784ed75b"
	schema174 = "ce3aacb60e5f3f40f03cbe071637ac1218ff4255fb7fff314642e6b7b416317d"
	schema175 = "54d6dcddb755001aa9ba36a92056d29c9a6a044d60f863e9d5de64cd96ea4d6e"
	schema176 = "4af6f8b91484395ea51813a429338640f875baf8e919f972e3324d29de5afc13"
	schema177 = "5d98d75e3cc537c5735264ac6a46a4c521c3000c3115e483e68be6fe19c6faa6"

	schema178 = "c8e0849352a409bf1da31182bd41896c213073928103d1425b7492168bea0394"
	schema179 = "04760a4bc5330bec13363a6f5b9f05019cc67982d2ece25fe844c01d0305e42c"
	schema180 = "36df0bd182ab242d1608f158bea97406f406f3a68d554841c6f171caa33b7404"
	schema181 = "7ac54b9c66af66fa941f1c251d2cf8bedf8129929b14146b3f1f762a276452e6"
	schema182 = "20d5e37e1f9ee38bfca48a9856e1c3ff5d0c5d68a9d64455df8d0a7f6de11902"

	unsupportedConnectorSchema = "c82fb870c7ed92488fbe33daf9f0693ffdee5aebff9f48db6fa115fdf99ce83b"
)

//go:embed migrations/149-to-150.sql
var migration149To150 string

//go:embed migrations/150-to-162.sql
var migration150To162 string

//go:embed migrations/162-to-166.sql
var migration162To166 string

//go:embed migrations/166-to-167.sql
var migration166To167 string

//go:embed migrations/167-to-168.sql
var migration167To168 string

//go:embed migrations/168-to-169.sql
var migration168To169 string

//go:embed migrations/169-to-170.sql
var migration169To170 string

//go:embed migrations/170-to-171.sql
var migration170To171 string

//go:embed migrations/171-to-172.sql
var migration171To172 string

//go:embed migrations/172-to-173.sql
var migration172To173 string

//go:embed migrations/173-to-174.sql
var migration173To174 string

//go:embed migrations/174-to-175.sql
var migration174To175 string

//go:embed migrations/175-to-176.sql
var migration175To176 string

//go:embed migrations/176-to-177.sql
var migration176To177 string

//go:embed migrations/177-to-178.sql
var migration177To178 string

//go:embed migrations/178-to-179.sql
var migration178To179 string

//go:embed migrations/179-to-180.sql
var migration179To180 string

//go:embed migrations/180-to-181.sql
var migration180To181 string

//go:embed migrations/181-to-182.sql
var migration181To182 string

type schemaMigration struct {
	from, to string
	sql      string
	precheck func(context.Context, *sql.Conn) error
}

func schemaMigrations() []schemaMigration {
	return []schemaMigration{
		{schema149, schema150, migration149To150, nil},
		{schema150, schema162, migration150To162, nil},
		{schema162, schema166, migration162To166, nil},
		{schema166, schema167, migration166To167, requireNoHarnessV1Records},
		{schema167, schema168, migration167To168, nil},
		{schema168, schema169, migration168To169, nil},
		{schema169, schema170, migration169To170, nil},
		{schema170, schema171, migration170To171, nil},
		{schema171, schema172, migration171To172, nil},
		{schema172, schema173, migration172To173, nil},
		{schema173, schema174, migration173To174, nil},
		{schema174, schema175, migration174To175, nil},
		{schema175, schema176, migration175To176, nil},
		{schema176, schema177, migration176To177, nil},
		{schema177, schema178, migration177To178, nil},
		{schema178, schema179, migration178To179, nil},
		{schema179, schema180, migration179To180, nil},
		{schema180, schema181, migration180To181, nil},
		{schema181, schema182, migration181To182, nil},
	}
}

type versionUpgrade struct {
	from, to        int
	fromLayout, sql string
	toLayout        string
}

func versionUpgrades() []versionUpgrade {
	return []versionUpgrade{
		{from: 1, to: 2, fromLayout: schema168, sql: migration168To169, toLayout: schema169},
		{from: 2, to: 3, fromLayout: schema169, sql: migration169To170, toLayout: schema170},
		{from: 3, to: 4, fromLayout: schema170, sql: migration170To171, toLayout: schema171},
		{from: 4, to: 5, fromLayout: schema171, sql: migration171To172, toLayout: schema172},
		{from: 5, to: 6, fromLayout: schema172, sql: migration172To173, toLayout: schema173},
		{from: 6, to: 7, fromLayout: schema173, sql: migration173To174, toLayout: schema174},
		{from: 7, to: 8, fromLayout: schema174, sql: migration174To175, toLayout: schema175},
		{from: 8, to: 9, fromLayout: schema175, sql: migration175To176, toLayout: schema176},
		{from: 9, to: 10, fromLayout: schema176, sql: migration176To177, toLayout: schema177},
		{from: 10, to: 11, fromLayout: schema177, sql: migration177To178, toLayout: schema178},
		{from: 11, to: 12, fromLayout: schema178, sql: migration178To179, toLayout: schema179},
		{from: 12, to: 13, fromLayout: schema179, sql: migration179To180, toLayout: schema180},
		{from: 13, to: 14, fromLayout: schema180, sql: migration180To181, toLayout: schema181},
		{from: 14, to: 15, fromLayout: schema181, sql: migration181To182, toLayout: schema182},
	}
}

func requireNoHarnessV1Records(ctx context.Context, conn *sql.Conn) error {
	for _, check := range []struct{ records, query string }{
		{"harness_v1_attempts", `SELECT COUNT(*) FROM harness_v1_attempts`},
		{"runtime_sessions", `SELECT COUNT(*) FROM runtime_sessions`},
		{"session_lineages", `SELECT COUNT(*) FROM session_lineages WHERE contract_version <> 'orka.harness.v2'`},
	} {
		var rows int
		if err := conn.QueryRowContext(ctx, check.query).Scan(&rows); err != nil {
			return err
		}
		if rows != 0 {
			return fmt.Errorf("SQLite store holds %d harness v1 %s records; harness v1 is no longer supported, so install a new harness v2 store", rows, check.records)
		}
	}
	return nil
}

func schemaFingerprint(schema map[string]string) string {
	names := make([]string, 0, len(schema))
	for name := range schema {
		names = append(names, name)
	}
	sort.Strings(names)
	hash := sha256.New()
	for _, name := range names {
		_, _ = fmt.Fprintf(hash, "%s\x00%s\n", name, normalizeSchemaSQL(schema[name]))
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

func upgradeSchema(db *sql.DB, path string, validationErr error) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	version, err := readSchemaVersion(conn)
	if err != nil {
		return err
	}
	if version != 0 {
		return upgradeVersionedSchema(ctx, conn, path, version, validationErr)
	}
	schema, err := readSchema(conn)
	if err != nil {
		return err
	}
	source := schemaFingerprint(schema)
	steps := schemaMigrations()
	first := -1
	for i, step := range steps {
		if step.from == source {
			first = i
			break
		}
	}
	if first < 0 {
		return validationErr
	}
	backup, err := backupSchemaDatabase(ctx, conn, path)
	if err != nil {
		return fmt.Errorf("back up SQLite before upgrade: %w", err)
	}
	log.FromContext(ctx).WithName("sqlite-store").Info("Retained SQLite pre-upgrade backup", "path", backup)
	if err := runSchemaMigrations(ctx, conn, source, steps[first:]); err != nil {
		return fmt.Errorf("upgrade SQLite (pre-upgrade backup %q): %w", backup, err)
	}
	return nil
}

func upgradeVersionedSchema(ctx context.Context, conn *sql.Conn, path string, from int, validationErr error) error {
	steps := versionUpgrades()
	first := -1
	for i, step := range steps {
		if step.from == from {
			first = i
			break
		}
	}
	if first < 0 {
		return validationErr
	}
	schema, err := readSchema(conn)
	if err != nil {
		return err
	}
	source := schemaFingerprint(schema)
	if source != steps[first].fromLayout {
		return validationErr
	}
	backup, err := backupSchemaDatabase(ctx, conn, path)
	if err != nil {
		return fmt.Errorf("back up SQLite before upgrade: %w", err)
	}
	log.FromContext(ctx).WithName("sqlite-store").Info("Retained SQLite pre-upgrade backup", "path", backup)
	if err := runVersionUpgrades(ctx, conn, from, source, steps[first:]); err != nil {
		return fmt.Errorf("upgrade SQLite (pre-upgrade backup %q): %w", backup, err)
	}
	return nil
}

func runVersionUpgrades(ctx context.Context, conn *sql.Conn, version int, source string, steps []versionUpgrade) error {
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), `ROLLBACK`) }()
	current, err := readSchemaVersion(conn)
	if err != nil {
		return err
	}
	if current != version {
		return fmt.Errorf("SQLite schema version changed after backup; refusing upgrade")
	}
	schema, err := readSchema(conn)
	if err != nil {
		return err
	}
	if schemaFingerprint(schema) != source {
		return fmt.Errorf("SQLite schema changed after backup; refusing upgrade")
	}
	identity, err := readDataset(conn)
	if err != nil {
		return err
	}
	for _, step := range steps {
		if step.from != version || step.fromLayout != source {
			return fmt.Errorf("SQLite version upgrades do not continue from version %d", version)
		}
		if _, err := conn.ExecContext(ctx, step.sql); err != nil {
			return fmt.Errorf("apply SQLite schema version %d upgrade: %w", step.to, err)
		}
		schema, err = readSchema(conn)
		if err != nil {
			return err
		}
		if schemaFingerprint(schema) != step.toLayout {
			return fmt.Errorf("SQLite schema version %d upgrade produced an unexpected layout", step.to)
		}
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", step.to)); err != nil {
			return err
		}
		version, source = step.to, step.toLayout
	}
	if version != SchemaVersion {
		return fmt.Errorf("SQLite version upgrades end at version %d, not %d", version, SchemaVersion)
	}
	if err := validateSchema(schema, currentSchemaStatements()); err != nil {
		return err
	}
	upgraded, err := readDataset(conn)
	if err != nil {
		return err
	}
	if upgraded != identity {
		return fmt.Errorf("SQLite schema upgrade changed the dataset identity")
	}
	if _, err := readDatasetBinding(ctx, conn); err != nil {
		return err
	}
	if err := checkSchemaIntegrity(ctx, conn); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `COMMIT`)
	return err
}

func runSchemaMigrations(ctx context.Context, conn *sql.Conn, source string, steps []schemaMigration) error {
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), `ROLLBACK`) }()
	version, err := readSchemaVersion(conn)
	if err != nil {
		return err
	}
	if version != 0 {
		return fmt.Errorf("unsupported SQLite schema version %d before upgrade", version)
	}
	schema, err := readSchema(conn)
	if err != nil {
		return err
	}
	if schemaFingerprint(schema) != source {
		return fmt.Errorf("SQLite schema changed after backup; refusing upgrade")
	}
	for _, step := range steps {
		if step.from != source {
			return fmt.Errorf("SQLite migration chain does not match source layout")
		}
		if step.precheck != nil {
			if err := step.precheck(ctx, conn); err != nil {
				return err
			}
		}
		if _, err := conn.ExecContext(ctx, step.sql); err != nil {
			return fmt.Errorf("apply SQLite transition %s: %w", step.from, err)
		}
		schema, err = readSchema(conn)
		if err != nil {
			return err
		}
		if schemaFingerprint(schema) != step.to {
			return fmt.Errorf("SQLite transition produced an unexpected layout")
		}
		source = step.to
	}
	if err := validateSchema(schema, currentSchemaStatements()); err != nil {
		return err
	}
	if err := initializeDatasetRecord(conn, datasetOriginAdopted); err != nil {
		return err
	}
	if err := checkSchemaIntegrity(ctx, conn); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `COMMIT`)
	return err
}

func backupSchemaDatabase(ctx context.Context, conn *sql.Conn, path string) (string, error) {
	file, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".pre-upgrade-*.db")
	if err != nil {
		return "", err
	}
	backup := file.Name()
	complete := false
	defer func() {
		if !complete {
			_ = os.Remove(backup)
		}
	}()
	if err := file.Close(); err != nil {
		return "", err
	}
	if _, err := conn.ExecContext(ctx, `VACUUM INTO ?`, backup); err != nil {
		return "", err
	}
	copyDB, err := sql.Open("sqlite", sqliteDSN(backup))
	if err != nil {
		return "", err
	}
	integrityErr := checkSchemaIntegrity(ctx, copyDB)
	closeErr := copyDB.Close()
	if integrityErr != nil {
		return "", fmt.Errorf("verify SQLite backup: %w", integrityErr)
	}
	if closeErr != nil {
		return "", closeErr
	}
	for _, name := range []string{backup, filepath.Dir(backup)} {
		f, err := os.Open(name)
		if err != nil {
			return "", err
		}
		syncErr := f.Sync()
		closeErr := f.Close()
		if syncErr != nil {
			return "", syncErr
		}
		if closeErr != nil {
			return "", closeErr
		}
	}
	complete = true
	return backup, nil
}

func checkSchemaIntegrity(ctx context.Context, q schemaQuerier) error {
	var result string
	if err := q.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&result); err != nil {
		return fmt.Errorf("SQLite integrity_check: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("SQLite integrity_check failed")
	}
	rows, err := q.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		return fmt.Errorf("SQLite foreign_key_check failed")
	}
	return rows.Err()
}
