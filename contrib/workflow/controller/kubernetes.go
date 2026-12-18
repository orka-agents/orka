package main

import (
	"context"
	"errors"
	"maps"
	"time"

	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/orka-agents/orka/contrib/workflow/internal/runner"
)

var workflowKind = schema.GroupVersionKind{Group: "workflow.orka.ai", Version: "v1alpha1", Kind: "Workflow"}

type workflow struct {
	meta.PartialObjectMetadata `json:",inline"`
	Spec                       templateRef        `json:"spec"`
	Status                     *runner.Checkpoint `json:"status,omitempty"`
}

type workflowList struct {
	meta.TypeMeta `json:",inline"`
	meta.ListMeta `json:"metadata"`
	Items         []workflow `json:"items"`
}

func init() { registerWorkflows(scheme.Scheme) }

func registerWorkflows(s *runtime.Scheme) {
	meta.AddToGroupVersion(s, workflowKind.GroupVersion())
	s.AddKnownTypeWithName(workflowKind, &workflow{})
	s.AddKnownTypeWithName(workflowKind.GroupVersion().WithKind("WorkflowList"), &workflowList{})
}

func (w *workflow) DeepCopy() *workflow {
	out := *w
	w.DeepCopyInto(&out.PartialObjectMetadata)
	if w.Status != nil {
		out.Status = new(*w.Status)
		out.Status.Steps = maps.Clone(w.Status.Steps)
		for k, p := range w.Status.Steps {
			if p != nil {
				out.Status.Steps[k] = new(*p)
			}
		}
	}
	return &out
}

func (w *workflow) DeepCopyObject() runtime.Object { return w.DeepCopy() }

func (l *workflowList) DeepCopyObject() runtime.Object {
	out := *l
	l.DeepCopyInto(&out.ListMeta)
	out.Items = make([]workflow, len(l.Items))
	for i := range l.Items {
		out.Items[i] = *l.Items[i].DeepCopy()
	}
	return &out
}

type statusStore struct {
	client client.Client
	object *workflow
}

func (s statusStore) Load() (runner.Checkpoint, error) {
	id := string(s.object.UID)
	if s.object.Status == nil {
		return runner.Checkpoint{ID: id}, nil
	}
	state := *s.object.Status
	if state.ID != id || state.Digest == "" {
		return runner.Checkpoint{}, errors.New("status does not belong to this Workflow")
	}
	return state, nil
}

func (s statusStore) Save(ctx context.Context, state runner.Checkpoint) error {
	obj := s.object
	if obj.ResourceVersion == "" || obj.DeletionTimestamp != nil || string(obj.UID) != state.ID {
		return errors.New("invalid Workflow version")
	}
	obj.Status = &state
	update := obj.DeepCopy()
	if err := s.client.Status().Update(ctx, update); err != nil {
		return err
	}
	obj.ResourceVersion = update.ResourceVersion
	return nil
}

type workflowController struct {
	client          client.Client
	api             runner.Client
	templates       catalog
	taskWatchSynced func() bool
}

var errUnavailable = errors.New("workflow template is not loaded at the requested digest")

func (c workflowController) open(obj *workflow) (*runner.Run, error) {
	if obj.Namespace != c.api.Namespace || obj.DeletionTimestamp != nil {
		return nil, errors.New("invalid Workflow target")
	}
	template, ok := c.templates[obj.Spec]
	if !ok {
		return nil, errUnavailable
	}
	return template.Open(statusStore{client: c.client, object: obj})
}

func (c workflowController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	obj := &workflow{}
	if err := c.client.Get(ctx, req.NamespacedName, obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if obj.DeletionTimestamp != nil || (obj.Status != nil && obj.Status.Phase == "Rejected") {
		return ctrl.Result{}, nil
	}
	r, err := c.open(obj)
	if errors.Is(err, errUnavailable) && obj.Status == nil {
		obj.Status = &runner.Checkpoint{Phase: "Rejected", Reason: "TemplateNotLoaded"}
		return ctrl.Result{}, c.client.Status().Update(ctx, obj)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if c.taskWatchSynced != nil && c.taskWatchSynced() {
		r.PollInterval = 30 * time.Second
	}
	if err := r.Advance(ctx); err != nil {
		return ctrl.Result{}, err
	}
	_, next := r.Status()
	if next.IsZero() {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: max(time.Millisecond, time.Until(next))}, nil
}
