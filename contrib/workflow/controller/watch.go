package main

import (
	"context"

	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/metadata/metadatainformer"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	crmanager "sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/orka-agents/orka/contrib/workflow/internal/runner"
)

func runID(o client.Object) []string { return []string{string(o.GetUID())} }

func (c workflowController) taskEvents(ctx context.Context, mgr ctrl.Manager) (*source.Informer, error) {
	err := mgr.GetFieldIndexer().IndexField(ctx, &workflow{}, runner.RunLabel, runID)
	if err != nil {
		return nil, err
	}
	m, err := metadata.NewForConfig(mgr.GetConfig())
	if err != nil {
		return nil, err
	}
	tasks := schema.GroupVersionResource{Group: "core.orka.ai", Version: "v1alpha1", Resource: "tasks"}
	informer := metadatainformer.NewFilteredMetadataInformer(m, tasks, c.api.Namespace, 0, nil,
		func(opts *meta.ListOptions) { opts.LabelSelector = runner.RunLabel }).Informer()
	err = mgr.Add(crmanager.RunnableFunc(func(ctx context.Context) error {
		informer.RunWithContext(ctx)
		return nil
	}))
	if err != nil {
		return nil, err
	}
	return &source.Informer{Informer: informer, Handler: handler.EnqueueRequestsFromMapFunc(c.taskRequests),
		Predicates: []predicate.Predicate{predicate.ResourceVersionChangedPredicate{}}}, nil
}

func (c workflowController) taskRequests(ctx context.Context, task client.Object) []ctrl.Request {
	id := task.GetLabels()[runner.RunLabel]
	submission := task.GetAnnotations()[runner.SubmissionKey]
	if id == "" || submission == "" || task.GetNamespace() != c.api.Namespace || task.GetUID() == "" {
		return nil
	}
	var matches workflowList
	selector := client.MatchingFields{runner.RunLabel: id}
	if err := c.client.List(ctx, &matches, client.InNamespace(c.api.Namespace), selector); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "cannot route Task notification; polling will retry")
		return nil
	}
	for i := range matches.Items {
		w := &matches.Items[i]
		if w.DeletionTimestamp != nil || string(w.UID) != id || w.Status == nil || w.Status.ID != id {
			continue
		}
		for _, step := range w.Status.Steps {
			if step != nil && step.Phase == "Running" && step.Task.Name == task.GetName() &&
				step.Task.UID == string(task.GetUID()) && step.Task.Submission == submission {
				return []ctrl.Request{{NamespacedName: client.ObjectKeyFromObject(w)}}
			}
		}
	}
	return nil
}
