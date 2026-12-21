/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/connectors"
	"github.com/orka-agents/orka/internal/githubauth"
	"github.com/orka-agents/orka/internal/store"
)

const (
	InvitePending  = "Pending"
	InviteAccepted = "Accepted"
	InviteRefused  = "Refused"
	InviteExpired  = "Expired"
)

const maxPendingInvites = 64

const inviteCompletionTimeout = 2 * time.Minute

const inviteRetention = time.Hour

const inviteOutcomeRetry = time.Second

type InviteResponse struct {
	ID              string    `json:"id"`
	Login           string    `json:"login"`
	State           string    `json:"state"`
	Message         string    `json:"message,omitempty"`
	UserCode        string    `json:"userCode,omitempty"`
	VerificationURI string    `json:"verificationURI,omitempty"`
	ExpiresAt       time.Time `json:"expiresAt"`
	Connection      string    `json:"connection,omitempty"`
	AgentHost       bool      `json:"agentHost"`
}

const (
	inviteRecordUserKey = "orka.ai/github-invites"
	inviteRecordKind    = "invite"
)

const inviteLostMessage = "the controller restarted before this invite finished, and Orka keeps no device code to resume it; run the command again for a new code"

var errTooManyInvites = errors.New("too many invites are pending")

type githubInvites struct {
	mu       sync.Mutex
	records  store.AHPStore
	polling  map[string]InviteResponse
	unstored map[string]InviteResponse
}

func newGitHubInvites(records store.AHPStore) *githubInvites {
	return &githubInvites{records: records, polling: map[string]InviteResponse{}, unstored: map[string]InviteResponse{}}
}

func (i *githubInvites) view(invite InviteResponse) InviteResponse {
	if outcome, ok := i.unstored[invite.ID]; ok {
		return outcome
	}
	if _, polled := i.polling[invite.ID]; invite.State == InvitePending && !polled {
		invite.State, invite.Message = InviteExpired, inviteLostMessage
		invite.UserCode, invite.VerificationURI = "", ""
	}
	return invite
}

func (i *githubInvites) load(ctx context.Context, id string) (InviteResponse, error) {
	record, err := i.records.GetAHPRecord(ctx, inviteRecordUserKey, inviteRecordKind, id)
	if err != nil {
		return InviteResponse{}, err
	}
	var invite InviteResponse
	if err := json.Unmarshal(record.Value, &invite); err != nil {
		return InviteResponse{}, fmt.Errorf("decode invite %s: %w", id, err)
	}
	return invite, nil
}

func (i *githubInvites) save(ctx context.Context, invite InviteResponse) error {
	raw, err := json.Marshal(invite)
	if err != nil {
		return err
	}
	return i.records.PutAHPRecord(ctx, store.AHPRecord{
		UserKey: inviteRecordUserKey, Kind: inviteRecordKind, Key: invite.ID, Value: raw, UpdatedAt: time.Now().UTC(),
	})
}

func (i *githubInvites) get(ctx context.Context, id string) (InviteResponse, error) {
	if i.records == nil {
		return InviteResponse{}, store.ErrNotFound
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if outcome, ok := i.unstored[id]; ok {
		return outcome, nil
	}
	invite, err := i.load(ctx, id)
	if err != nil {
		return InviteResponse{}, err
	}
	return i.view(invite), nil
}

func (i *githubInvites) add(ctx context.Context, invite InviteResponse) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	records, err := i.records.ListAHPRecords(ctx, inviteRecordUserKey, inviteRecordKind)
	if err != nil {
		return err
	}
	pending := 0
	for _, record := range records {
		var held InviteResponse
		if json.Unmarshal(record.Value, &held) != nil {
			continue
		}
		switch {
		case i.view(held).State == InvitePending:
			pending++
		case time.Since(held.ExpiresAt) > inviteRetention:
			if err := i.records.DeleteAHPRecord(ctx, inviteRecordUserKey, inviteRecordKind, record.Key); err != nil {
				return err
			}
			delete(i.unstored, record.Key)
		}
	}
	if pending >= maxPendingInvites {
		return errTooManyInvites
	}
	if err := i.save(ctx, invite); err != nil {
		return err
	}
	i.polling[invite.ID] = invite
	return nil
}

func (i *githubInvites) started(ctx context.Context, id string, code githubauth.DeviceCode, expires time.Time, agentHost bool) (InviteResponse, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	invite, err := i.load(ctx, id)
	if err != nil {
		return InviteResponse{}, err
	}
	invite.UserCode, invite.VerificationURI, invite.ExpiresAt, invite.AgentHost = code.UserCode, code.VerificationURI, expires, agentHost
	if err := i.save(ctx, invite); err != nil {
		return InviteResponse{}, err
	}
	i.polling[id] = invite
	return invite, nil
}

func (i *githubInvites) drop(ctx context.Context, id string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	delete(i.polling, id)
	if err := i.records.DeleteAHPRecord(ctx, inviteRecordUserKey, inviteRecordKind, id); err != nil {
		log.Error(err, "could not delete an invite that never started", "invite", id)
	}
}

func (i *githubInvites) finish(id, state, message, connection string) {
	i.mu.Lock()
	invite, ok := i.polling[id]
	if !ok {
		i.mu.Unlock()
		return
	}
	delete(i.polling, id)
	invite.State, invite.Message, invite.Connection = state, message, connection
	invite.UserCode, invite.VerificationURI = "", ""
	i.unstored[id] = invite
	i.mu.Unlock()
	i.storeOutcome(invite)
}

func (i *githubInvites) storeOutcome(outcome InviteResponse) {
	giveUp := outcome.ExpiresAt.Add(inviteRetention)
	for delay := inviteOutcomeRetry; ; delay = min(2*delay, 30*inviteOutcomeRetry) {
		ctx, cancel := context.WithTimeout(context.Background(), inviteCompletionTimeout)
		err := i.save(ctx, outcome)
		cancel()
		if err == nil || time.Now().Add(delay).After(giveUp) {
			if err != nil {
				log.Error(err, "gave up recording an invite's outcome after its retention ended", "invite", outcome.ID, "state", outcome.State)
			}
			i.mu.Lock()
			if i.unstored[outcome.ID] == outcome {
				delete(i.unstored, outcome.ID)
			}
			i.mu.Unlock()
			return
		}
		log.Error(err, "could not record an invite's outcome; serving it from memory and trying again", "invite", outcome.ID, "state", outcome.State)
		time.Sleep(delay)
	}
}

type createInviteRequest struct {
	Login string `json:"login"`
}

func (h *Handlers) CreateInvite(c fiber.Ctx) error {
	ui := GetUserInfo(c)
	if ui == nil || ui.AuthType != AuthTypeTokenReview {
		return fiber.NewError(fiber.StatusForbidden, "inviting needs Kubernetes credentials allowed to create agenthosts")
	}
	cfg := h.githubSignIn
	if !cfg.Enabled || !h.connectors.Enabled {
		return fiber.NewError(fiber.StatusNotImplemented, "GitHub sign-in is not enabled on this controller")
	}
	if h.invites.records == nil {
		return fiber.NewError(fiber.StatusNotImplemented, "this controller has no store to hold invites")
	}
	if !cfg.CreateHosts {
		return fiber.NewError(fiber.StatusNotImplemented, "this controller starts no agent hosts for sign-ins (--github-sign-in-create-hosts=false), so it has nothing to invite to")
	}
	var req createInviteRequest
	if err := decodeStrictJSON(c.Body(), &req); err != nil {
		return err
	}
	login := strings.TrimSpace(req.Login)
	if login == "" || len(login) > 39 || strings.ContainsAny(login, " /@") {
		return fiber.NewError(fiber.StatusBadRequest, "login must be a GitHub login")
	}
	ctx := c.Context()
	provider, err := h.signInProvider(ctx)
	if err != nil {
		return err
	}
	created, err := h.providerOAuthConfig(ctx, provider)
	if err != nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "the GitHub App is not configured")
	}
	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, "could not create the invite")
	}
	id := hex.EncodeToString(idBytes)
	err = h.invites.add(ctx, InviteResponse{ID: id, Login: login, State: InvitePending, ExpiresAt: cfg.now().Add(time.Hour).UTC()})
	if errors.Is(err, errTooManyInvites) {
		return fiber.NewError(fiber.StatusTooManyRequests, err.Error())
	}
	if err != nil {
		log.Error(err, "could not record an invite")
		return fiber.NewError(fiber.StatusServiceUnavailable, "could not record the invite")
	}
	code, err := cfg.GitHub.StartDeviceFlow(ctx, provider.Spec.OAuth.ClientID)
	if err != nil {
		h.invites.drop(context.WithoutCancel(ctx), id)
		return fiber.NewError(fiber.StatusBadGateway, "could not start GitHub's device flow")
	}
	expires := cfg.now().Add(time.Duration(max(code.ExpiresIn, 60)) * time.Second).UTC()
	response, err := h.invites.started(ctx, id, code, expires, provider.Spec.AgentHost != nil && cfg.CreateHosts)
	if err != nil {
		log.Error(err, "could not record an invite's device code", "invite", id)
		h.invites.drop(context.WithoutCancel(ctx), id)
		return fiber.NewError(fiber.StatusServiceUnavailable, "could not record the invite")
	}
	go h.completeInvite(id, login, provider.DeepCopy(), created, code, expires)
	return c.Status(fiber.StatusCreated).JSON(response)
}

func (h *Handlers) GetInvite(c fiber.Ctx) error {
	if ui := GetUserInfo(c); ui == nil || ui.AuthType != AuthTypeTokenReview {
		return fiber.NewError(fiber.StatusForbidden, "invites need Kubernetes credentials allowed to create agenthosts")
	}
	invite, err := h.invites.get(c.Context(), c.Params("id"))
	if errors.Is(err, store.ErrNotFound) {
		return fiber.NewError(fiber.StatusNotFound, "no such invite")
	}
	if err != nil {
		log.Error(err, "could not read an invite")
		return fiber.NewError(fiber.StatusServiceUnavailable, "could not read the invite")
	}
	return c.JSON(invite)
}

func (h *Handlers) completeInvite(id, login string, provider *corev1alpha1.ConnectorProvider, created connectors.OAuthProviderConfig,
	code githubauth.DeviceCode, expires time.Time) {
	waiting, stopWaiting := context.WithDeadline(context.Background(), expires)
	defer stopWaiting()
	cfg := h.githubSignIn
	tokens, err := cfg.GitHub.PollDeviceFlow(waiting, provider.Spec.OAuth.ClientID, code)
	if errors.Is(err, githubauth.ErrDeviceFlowDenied) || errors.Is(err, context.DeadlineExceeded) {
		h.invites.finish(id, InviteExpired, "the code was not approved in time, or was declined", "")
		return
	}
	if err != nil {
		h.invites.finish(id, InviteRefused, "GitHub's device flow failed; invite again", "")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), inviteCompletionTimeout)
	defer cancel()
	oauth, oauthErr := h.providerOAuthConfig(ctx, provider)
	if oauthErr != nil {
		oauth = created
	}
	revoke := func(tokens ...string) (note string, failed bool) {
		revokeCtx, cancelRevocation := context.WithTimeout(context.Background(), inviteCompletionTimeout)
		defer cancelRevocation()
		revocation := h.inviteRevocationConfig(revokeCtx, provider, created.ClientID, oauth)
		attempted := false
		for _, token := range tokens {
			if token == "" {
				continue
			}
			attempted = true
			err := cfg.GitHub.DeleteToken(revokeCtx, revocation.ClientID, revocation.ClientSecret, token)
			if err != nil && (created.ClientID != revocation.ClientID || created.ClientSecret != revocation.ClientSecret) {
				err = cfg.GitHub.DeleteToken(revokeCtx, created.ClientID, created.ClientSecret, token)
			}
			if err != nil {
				log.Error(err, "could not revoke an invite's GitHub token", "invite", id)
				failed = true
			}
		}
		switch {
		case failed:
			return "; revoking the approved GitHub token failed, so it may still be active", true
		case attempted:
			return "; the approved GitHub token was revoked", false
		}
		return "", false
	}
	refuse := func(message string, tokens ...string) {
		note, _ := revoke(tokens...)
		h.invites.finish(id, InviteRefused, message+note, "")
	}
	if oauthErr != nil {
		refuse("the GitHub App is not configured", tokens.AccessToken)
		return
	}
	current, err := h.signInProvider(ctx)
	if err != nil || current.UID != provider.UID || current.Generation != provider.Generation ||
		connectors.ProviderAuthorityDigest(current) != connectors.ProviderAuthorityDigest(provider) {
		refuse("the GitHub provider changed while the invite was pending", tokens.AccessToken)
		return
	}
	user, tokens, refusal, unused := h.inviteIdentity(ctx, oauth, login, tokens)
	if refusal != "" {
		refuse(refusal, unused)
		return
	}
	if err := cfg.GitHub.RequireMember(ctx, tokens.AccessToken, user.Login, cfg.Allowed); err != nil {
		if errors.Is(err, githubauth.ErrNotMember) {
			refuse("the invited account is not an active member of a GitHub org or team allowed to sign in", tokens.AccessToken)
		} else {
			refuse("GitHub could not confirm the invited account's membership; invite again shortly", tokens.AccessToken)
		}
		return
	}
	if tokens.ExpiresIn <= 0 || strings.TrimSpace(tokens.RefreshToken) == "" {
		refuse("GitHub gave the approved token no expiry or refresh token; turn on user-token expiration in the GitHub App, then invite again", tokens.AccessToken)
		return
	}
	ui := &UserInfo{
		AuthType: AuthTypeGitHubSession, Issuer: githubauth.Issuer, Subject: strconv.FormatInt(user.ID, 10),
		Username: user.Login, Namespace: h.watchNamespace,
	}
	connection, held, _, err := h.linkGitHubSignIn(ctx, ui, provider, oauth, tokens, !cfg.CreateHosts)
	if errors.Is(err, errSignInLinkUnrecorded) {
		h.invites.finish(id, InviteAccepted, inviteAcceptedMessage(provider, cfg.CreateHosts)+" once Orka finishes recording the link", connection.Name)
		return
	}
	if err != nil && !held {
		refuse("the GitHub account could not be linked", tokens.AccessToken)
		return
	}
	if err != nil {
		h.invites.finish(id, InviteRefused, "the GitHub account could not be linked; invite again", "")
		return
	}
	message := inviteAcceptedMessage(provider, cfg.CreateHosts)
	if !held {
		if note, failed := revoke(tokens.AccessToken); failed {
			message += "; the approved GitHub token was not needed" + note
		}
	}
	h.invites.finish(id, InviteAccepted, message, connection.Name)
}

func (h *Handlers) inviteRevocationConfig(ctx context.Context, provider *corev1alpha1.ConnectorProvider,
	issuingClientID string, fallback connectors.OAuthProviderConfig) connectors.OAuthProviderConfig {
	revocation := fallback
	current := &corev1alpha1.ConnectorProvider{}
	if err := h.providerReader().Get(ctx, client.ObjectKeyFromObject(provider), current); err == nil &&
		current.Spec.OAuth.ClientID == issuingClientID {
		if latest, err := h.providerOAuthConfig(ctx, current); err == nil {
			revocation = latest
		}
	}
	return revocation
}

func (h *Handlers) inviteIdentity(ctx context.Context, oauth connectors.OAuthProviderConfig, login string,
	tokens githubauth.Tokens) (user githubauth.User, linked githubauth.Tokens, refusal, unused string) {
	github := h.githubSignIn.GitHub
	user, err := github.CheckToken(ctx, oauth.ClientID, oauth.ClientSecret, tokens.AccessToken)
	if err != nil {
		return user, tokens, "the approved GitHub token could not be checked", tokens.AccessToken
	}
	if !strings.EqualFold(user.Login, login) {
		return user, tokens, "the code was approved by another GitHub account", tokens.AccessToken
	}
	if strings.TrimSpace(tokens.RefreshToken) == "" {
		return user, tokens, "", ""
	}
	refreshed, err := h.connectors.OAuth.Refresh(ctx, oauth, tokens.RefreshToken)
	if err != nil {
		return user, tokens, "GitHub did not accept the refresh token", tokens.AccessToken
	}
	again, err := github.CheckToken(ctx, oauth.ClientID, oauth.ClientSecret, refreshed.AccessToken)
	if err != nil || again.ID != user.ID {
		return user, tokens, "GitHub issued tokens for another account", refreshed.AccessToken
	}
	if !strings.EqualFold(again.Login, login) {
		return user, tokens, "the code was approved by another GitHub account", refreshed.AccessToken
	}
	linked = githubauth.Tokens{AccessToken: refreshed.AccessToken, RefreshToken: refreshed.RefreshToken}
	if !refreshed.ExpiresAt.IsZero() {
		linked.ExpiresIn = int(max(time.Until(refreshed.ExpiresAt), 0) / time.Second)
	}
	return again, linked, "", ""
}

func inviteAcceptedMessage(provider *corev1alpha1.ConnectorProvider, createHosts bool) string {
	if provider.Spec.AgentHost == nil || !createHosts {
		return "linked; this Orka starts no agent host for it"
	}
	return "linked; Orka is starting their Copilot environment"
}
