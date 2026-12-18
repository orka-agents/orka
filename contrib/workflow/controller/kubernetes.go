package main

import (
	"context"
	"errors"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/json"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/orka-agents/orka/contrib/workflow/internal/runner"
)

var workflowKind = schema.GroupVersionKind{Group: "workflow.orka.ai", Version: "v1alpha1", Kind: "Workflow"}

func workflowObject() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(workflowKind)
	return obj
}

type statusStore struct {
	client client.Client
	object *unstructured.Unstructured
}

func (s statusStore) Load() (runner.Checkpoint, error) {
	id := string(s.object.GetUID())
	status, ok := s.object.Object["status"]
	if !ok {
		return runner.Checkpoint{ID: id}, nil
	}
	data, err := json.Marshal(status)
	if err != nil {
		return runner.Checkpoint{}, err
	}
	var state runner.Checkpoint
	if err = json.Unmarshal(data, &state); err != nil {
		return runner.Checkpoint{}, err
	}
	if state.ID != id || state.Digest == "" {
		return runner.Checkpoint{}, errors.New("status does not belong to this Workflow")
	}
	return state, nil
}

func (s statusStore) Save(ctx context.Context, state runner.Checkpoint) error {
	if s.object.GetResourceVersion() == "" || s.object.GetDeletionTimestamp() != nil ||
		string(s.object.GetUID()) != state.ID {
		return errors.New("invalid Workflow version")
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	var status map[string]any
	if err = json.Unmarshal(data, &status); err != nil {
		return err
	}
	s.object.Object["status"] = status
	return s.client.Status().Update(ctx, s.object)
}

type workflowController struct {
	client    client.Client
	api       runner.Client
	templates catalog
}

var errUnavailable = errors.New("workflow template is not loaded at the requested digest")

func (c workflowController) open(ctx context.Context, obj *unstructured.Unstructured) (*runner.Run, error) {
	if obj.GetNamespace() != c.api.Namespace || obj.GetDeletionTimestamp() != nil {
		return nil, errors.New("invalid Workflow target")
	}
	name, _, _ := unstructured.NestedString(obj.Object, "spec", "template")
	digest, _, _ := unstructured.NestedString(obj.Object, "spec", "digest")
	data, ok := c.templates[templateRef{name, digest}]
	if !ok {
		return nil, errUnavailable
	}
	return runner.Open(ctx, data, c.api, statusStore{client: c.client, object: obj})
}

func (c workflowController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	obj := workflowObject()
	if err := c.client.Get(ctx, req.NamespacedName, obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	if obj.GetDeletionTimestamp() != nil || phase == "Rejected" {
		return ctrl.Result{}, nil
	}
	r, err := c.open(ctx, obj)
	if errors.Is(err, errUnavailable) && obj.Object["status"] == nil {
		obj.Object["status"] = map[string]any{"phase": "Rejected", "reason": "TemplateNotLoaded"}
		return ctrl.Result{}, c.client.Status().Update(ctx, obj)
	}
	if err != nil {
		return ctrl.Result{}, err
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
