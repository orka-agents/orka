package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/agentcontext"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateSoulText      = "Prefer short answers."
	teammateSoulConfigMap = "private-persona"
	teammateSoulKey       = "SOUL.md"
)

type teammateSoulInbox struct {
	*fakeTeammateInbox
	claims []storagev1.TeammateTurnRequest
}

func (i *teammateSoulInbox) AdvanceTeammateTurn(
	ctx context.Context, request storagev1.TeammateTurnRequest,
) (storagev1.TeammateTurn, error) {
	if request.Action == teammateTurnActionClaim {
		i.claims = append(i.claims, request)
	}
	return i.fakeTeammateInbox.AdvanceTeammateTurn(ctx, request)
}

type teammateSoulCachedClient struct{ client.Client }

func (teammateSoulCachedClient) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errors.New("the controller must not resolve references from its cache")
}

type teammateSoulFailingReader struct {
	client.Reader
	err error
}

func (r teammateSoulFailingReader) Get(
	ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption,
) error {
	if key.Name == teammateSoulConfigMap {
		return r.err
	}
	return r.Reader.Get(ctx, key, object, opts...)
}

func teammateSoulConfigMapObject() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: teammateTestMeta(teammateSoulConfigMap, "persona-uid"),
		Data:       map[string]string{teammateSoulKey: teammateSoulText},
	}
}

func teammateSoulReference(name, key string) *corev1alpha1.ConfigMapKeySelector {
	return &corev1alpha1.ConfigMapKeySelector{Name: name, Key: key}
}

func setTeammateTestPersona(t *testing.T, kube client.Client, change func(*corev1alpha1.AgentSpec)) {
	t.Helper()
	agent := &corev1alpha1.Agent{}
	require.NoError(t, kube.Get(t.Context(), client.ObjectKey{Namespace: teammateTestNamespace, Name: teammateTestAgent}, agent))
	agent.Spec.Soul, agent.Spec.SystemPrompt = nil, nil
	agent.Spec.Runtime.ContractVersion = new(corev1alpha1.AgentRuntimeContractHarnessV2)
	change(&agent.Spec)
	require.NoError(t, kube.Update(t.Context(), agent))
}

func TestTeammateClaimSuppliesUncachedSoulDigest(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		change func(*corev1alpha1.AgentSpec)
		want   string
	}{
		{name: "no soul", change: func(*corev1alpha1.AgentSpec) {}, want: agentcontext.Digest("")},
		{name: "role without a soul", change: func(spec *corev1alpha1.AgentSpec) {
			spec.SystemPrompt = &corev1alpha1.PromptSource{ConfigMapRef: teammateSoulReference(teammateSoulConfigMap, teammateSoulKey)}
		}, want: agentcontext.Digest("")},
		{name: "inline soul", change: func(spec *corev1alpha1.AgentSpec) {
			spec.Soul = &corev1alpha1.SoulSource{Inline: "Prefer long answers."}
		}, want: agentcontext.Digest("Prefer long answers.")},
		{name: "ConfigMap soul", change: func(spec *corev1alpha1.AgentSpec) {
			spec.Soul = &corev1alpha1.SoulSource{
				ConfigMapRef: teammateSoulReference(teammateSoulConfigMap, teammateSoulKey), Digest: agentcontext.Digest(teammateSoulText),
			}
		}, want: agentcontext.Digest(teammateSoulText)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newTeammateHarness(t, teammateSoulConfigMapObject())
			inbox := &teammateSoulInbox{fakeTeammateInbox: h.inbox}
			h.reconciler.Inbox = inbox
			h.reconciler.Client, h.reconciler.APIReader = teammateSoulCachedClient{h.client}, h.client
			setTeammateTestPersona(t, h.client, test.change)
			h.inbox.queued = []string{"entry-1"}
			h.run(t)

			require.Len(t, inbox.claims, 1)
			require.Equal(t, test.want, inbox.claims[0].SoulDigest)
			require.Equal(t, h.teammate(t).Spec.Charter.Digest, inbox.claims[0].CharterDigest)
			require.Len(t, h.tasks(t), 1)
		})
	}
}

func TestTeammateInvalidPersonaConsumesNoInput(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*corev1alpha1.AgentSpec){
		"soul with two sources": func(spec *corev1alpha1.AgentSpec) {
			spec.Soul = &corev1alpha1.SoulSource{
				Inline: teammateSoulText, ConfigMapRef: teammateSoulReference(teammateSoulConfigMap, teammateSoulKey),
			}
		},
		"soul ConfigMap missing": func(spec *corev1alpha1.AgentSpec) {
			spec.Soul = &corev1alpha1.SoulSource{
				ConfigMapRef: teammateSoulReference("private-absent", teammateSoulKey), Digest: agentcontext.Digest(teammateSoulText),
			}
		},
		"soul key missing": func(spec *corev1alpha1.AgentSpec) {
			spec.Soul = &corev1alpha1.SoulSource{
				ConfigMapRef: teammateSoulReference(teammateSoulConfigMap, "private-key"), Digest: agentcontext.Digest(teammateSoulText),
			}
		},
		"soul digest mismatch": func(spec *corev1alpha1.AgentSpec) {
			spec.Soul = &corev1alpha1.SoulSource{
				ConfigMapRef: teammateSoulReference(teammateSoulConfigMap, teammateSoulKey), Digest: agentcontext.Digest("another soul"),
			}
		},
		"soul on an unsupported runtime": func(spec *corev1alpha1.AgentSpec) {
			spec.Soul = &corev1alpha1.SoulSource{Inline: teammateSoulText}
			spec.Runtime.ContractVersion = nil
		},
		"role with two sources": func(spec *corev1alpha1.AgentSpec) {
			spec.SystemPrompt = &corev1alpha1.PromptSource{
				Inline: teammateSoulText, ConfigMapRef: teammateSoulReference(teammateSoulConfigMap, teammateSoulKey),
			}
		},
		"role ConfigMap missing": func(spec *corev1alpha1.AgentSpec) {
			spec.SystemPrompt = &corev1alpha1.PromptSource{ConfigMapRef: teammateSoulReference("private-absent", teammateSoulKey)}
		},
		"role key missing": func(spec *corev1alpha1.AgentSpec) {
			spec.SystemPrompt = &corev1alpha1.PromptSource{ConfigMapRef: teammateSoulReference(teammateSoulConfigMap, "private-key")}
		},
		"role over the runtime limit": func(spec *corev1alpha1.AgentSpec) {
			spec.SystemPrompt = &corev1alpha1.PromptSource{Inline: strings.Repeat("r", harnessv2.MaxAgentSystemPromptBytes+1)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newTeammateHarness(t, teammateSoulConfigMapObject())
			h.run(t)
			h.requireCondition(t, teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
			setTeammateTestPersona(t, h.client, change)
			h.inbox.queued = []string{"entry-1"}
			h.run(t)

			require.Nil(t, h.inbox.turn)
			require.Equal(t, []string{"entry-1"}, h.inbox.queued)
			require.NotContains(t, h.inbox.actions, "turn:"+teammateTurnActionClaim)
			require.Empty(t, h.tasks(t))
			h.requireCondition(t, teammateConditionReady, metav1.ConditionFalse, teammateReasonPersonaInvalid)
			condition := meta.FindStatusCondition(h.teammate(t).Status.Conditions, teammateConditionReady)
			for _, detail := range []string{"private-", teammateSoulText, "sha256:"} {
				require.NotContains(t, condition.Message, detail)
			}

			setTeammateTestPersona(t, h.client, func(*corev1alpha1.AgentSpec) {})
			h.run(t)
			require.NotNil(t, h.inbox.turn)
			require.Equal(t, "entry-1", h.inbox.turn.EntryID)
			h.requireCondition(t, teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
		})
	}
}

func TestTeammateRetriesUnreadablePersonaWithoutClaiming(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t, teammateSoulConfigMapObject())
	h.run(t)
	setTeammateTestPersona(t, h.client, func(spec *corev1alpha1.AgentSpec) {
		spec.Soul = &corev1alpha1.SoulSource{
			ConfigMapRef: teammateSoulReference(teammateSoulConfigMap, teammateSoulKey), Digest: agentcontext.Digest(teammateSoulText),
		}
	})
	h.inbox.queued = []string{"entry-1"}
	unavailable := errors.New("the API server is unavailable")
	h.reconciler.APIReader = teammateSoulFailingReader{Reader: h.client, err: unavailable}
	_, err := h.reconciler.Reconcile(t.Context(), teammateLifecycleRequest(teammateTestName))
	require.ErrorIs(t, err, unavailable)
	require.Nil(t, h.inbox.turn)
	require.Equal(t, []string{"entry-1"}, h.inbox.queued)
	h.requireCondition(t, teammateConditionReady, metav1.ConditionFalse, teammateReasonReconcileError)

	h.reconciler.APIReader = h.client
	h.run(t)
	require.NotNil(t, h.inbox.turn)
}

func TestTeammateLifecycleRotatesWhenSoulChanges(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	h.settled = true
	h.run()
	setSoul := func(text string) {
		setTeammateTestPersona(t, h.client, func(spec *corev1alpha1.AgentSpec) {
			if text != "" {
				spec.Soul = &corev1alpha1.SoulSource{Inline: text}
			}
		})
	}
	previousEpoch, previousQuestion := int64(1), ""
	for i, turn := range []struct {
		soul  string
		epoch int64
	}{
		{soul: "", epoch: 1},
		{soul: "", epoch: 1},
		{soul: teammateSoulText, epoch: 2},
		{soul: "Prefer long answers.", epoch: 3},
		{soul: "Prefer long answers.", epoch: 3},
		{soul: "", epoch: 4},
	} {
		setSoul(turn.soul)
		h.soul = turn.soul
		question := fmt.Sprintf("question %d", i)
		receipt := h.mustSend(fmt.Sprintf("key-%d", i), question)
		h.run()
		running, replay := h.beginTurn()
		require.Equal(t, receipt.EntryID, running.EntryID)
		require.Equal(t, turn.epoch, running.Epoch, "turn %d", i)
		require.Equal(t, agentcontext.Digest(turn.soul), running.SoulDigest)
		require.Equal(t, question, replay[len(replay)-1])
		if previousQuestion != "" {
			require.Equal(t, running.Epoch == previousEpoch, len(replay) > 2, "turn %d", i)
			if running.Epoch == previousEpoch {
				require.Contains(t, replay, previousQuestion)
			} else {
				require.NotContains(t, replay, previousQuestion)
			}
		}
		previousEpoch, previousQuestion = running.Epoch, question
		h.stageReply(running, fmt.Sprintf("answer %d", i))
		h.setTaskPhase(running.TaskName, corev1alpha1.TaskPhaseSucceeded)
		h.run()
	}

	h.mustSend("racing", "racing question")
	h.run()
	bound := h.turn()
	require.Equal(t, previousEpoch, bound.Epoch)
	setSoul(teammateSoulText)
	_, err := h.advanceTurn(bound, teammateLifecycleBegin, func(request *storagev1.TeammateTurnRequest) {
		request.AttemptID = "attempt-racing"
		request.CharterDigest = h.teammate().Spec.Charter.Digest
		request.SoulDigest = agentcontext.Digest(teammateSoulText)
	})
	require.ErrorIs(t, err, storagev1.ErrSessionConfigurationMismatch)
	require.Equal(t, bound, h.turn())
}
