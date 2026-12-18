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
)

var workflowKind = schema.GroupVersionKind{Group: "trial.orka.ai", Version: "v1alpha1", Kind: "Workflow"}

func workflowObject() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(workflowKind)
	return obj
}

type statusStore struct {
	client client.Client
	object *unstructured.Unstructured
}

func (s statusStore) load() (checkpoint, error) {
	id := string(s.object.GetUID())
	status, ok := s.object.Object["status"]
	if !ok {
		return checkpoint{ID: id}, nil
	}
	data, err := json.Marshal(status)
	if err != nil {
		return checkpoint{}, err
	}
	var state checkpoint
	if err = json.Unmarshal(data, &state); err != nil {
		return checkpoint{}, err
	}
	if state.ID != id || state.Digest == "" {
		return checkpoint{}, errors.New("status does not belong to this Workflow")
	}
	return state, nil
}

func (s statusStore) save(ctx context.Context, state checkpoint) error {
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
	client client.Client
	api    api
}

func (c workflowController) open(ctx context.Context, obj *unstructured.Unstructured) (*run, error) {
	if obj.GetNamespace() != c.api.namespace || obj.GetDeletionTimestamp() != nil {
		return nil, errors.New("invalid Workflow target")
	}
	definition, _, err := unstructured.NestedString(obj.Object, "spec", "definition")
	if err != nil {
		return nil, err
	}
	steps, err := parse([]byte(definition))
	if err != nil {
		return nil, err
	}
	r := &run{api: c.api, order: steps, store: statusStore{client: c.client, object: obj}, now: time.Now}
	if err := r.load(ctx, []byte(definition)); err != nil {
		return nil, err
	}
	return r, nil
}

func (c workflowController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	obj := workflowObject()
	if err := c.client.Get(ctx, req.NamespacedName, obj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if obj.GetDeletionTimestamp() != nil {
		return ctrl.Result{}, nil
	}
	r, err := c.open(ctx, obj)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.advance(ctx); err != nil {
		return ctrl.Result{}, err
	}
	_, next := r.status()
	if next.IsZero() {
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: max(time.Millisecond, time.Until(next))}, nil
}
