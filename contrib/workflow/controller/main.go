package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	authn "k8s.io/api/authentication/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metrics "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/orka-agents/orka/contrib/workflow/internal/runner"
)

const serveCommand = "serve"
const watchFlag = "--watch-tasks"

const usage = `usage: workflow-controller serve [--watch-tasks] FILE...
       workflow-controller submit FILE NAME
       workflow-controller approve|decline FILE NAME STEP RESOURCE_VERSION`

type templateRef struct {
	Name   string `json:"template"`
	Digest string `json:"digest"`
}
type catalog map[templateRef]*runner.Template

var templateName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,252}$`)

func (c workflowController) register(name string, data []byte) (templateRef, error) {
	if !templateName.MatchString(name) {
		return templateRef{}, errors.New("invalid template filename")
	}
	template, err := c.api.Compile(data)
	if err != nil {
		return templateRef{}, fmt.Errorf("invalid workflow template %q", name)
	}
	ref := templateRef{name, fmt.Sprintf("sha256:%x", sha256.Sum256(data))}
	c.templates[ref] = template
	return ref, nil
}

func submit(ctx context.Context, kube client.Client, key client.ObjectKey, ref templateRef) error {
	obj := &workflow{Spec: ref}
	obj.Name, obj.Namespace = key.Name, key.Namespace
	return kube.Create(ctx, obj)
}

func (c workflowController) decide(
	ctx context.Context, key client.ObjectKey, step, version, actor string, accept bool,
) error {
	obj := &workflow{}
	if err := c.client.Get(ctx, key, obj); err != nil {
		return err
	}
	if obj.GetResourceVersion() != version {
		return errors.New("workflow changed; review the current resource version")
	}
	if obj.Status == nil || obj.Status.Steps[step] == nil || obj.Status.Steps[step].Phase != "AwaitingApproval" {
		return errors.New("step is not awaiting approval")
	}
	r, err := c.open(obj)
	if err != nil {
		return err
	}
	return r.Decide(ctx, step, accept, actor)
}

func manager(cfg *rest.Config, namespace string) (ctrl.Manager, error) {
	return ctrl.NewManager(cfg, ctrl.Options{
		Controller: config.Controller{MaxConcurrentReconciles: 16},
		Cache:      cache.Options{DefaultNamespaces: map[string]cache.Config{namespace: {}}},
		Metrics:    metrics.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
	})
}

func (c workflowController) serve(ctx context.Context, cfg *rest.Config, watchTasks bool) error {
	mgr, err := manager(cfg, c.api.Namespace)
	if err != nil {
		return err
	}
	c.client = mgr.GetClient()
	builder := ctrl.NewControllerManagedBy(mgr).For(&workflow{}).Named("workflow")
	if watchTasks {
		events, err := c.taskEvents(ctx, mgr)
		if err != nil {
			return err
		}
		c.taskWatchSynced = events.Informer.HasSynced
		builder.WatchesRawSource(events)
	}
	if err := builder.Complete(c); err != nil {
		return err
	}
	return mgr.Start(ctx)
}

func execute(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return errors.New(usage)
	}
	op := args[0]
	api := runner.Client{Server: os.Getenv("ORKA_SERVER"), Namespace: os.Getenv("ORKA_NAMESPACE")}
	if len(validation.IsDNS1123Label(api.Namespace)) != 0 {
		return errors.New("set ORKA_NAMESPACE to one namespace")
	}
	paths := args[1:2]
	watchTasks := false
	if op == serveCommand {
		paths = args[1:]
		watchTasks = args[1] == watchFlag
		if watchTasks {
			paths = args[2:]
		}
		if len(paths) == 0 {
			return errors.New(usage)
		}
		api.Token = os.Getenv("ORKA_TOKEN")
		if api.Token == "" {
			return errors.New("set ORKA_TOKEN for the trusted Task submitter")
		}
		if err := api.Validate(); err != nil {
			return err
		}
	} else if len(args) != map[string]int{"submit": 3, "approve": 5, "decline": 5}[op] {
		return errors.New(usage)
	}
	c := workflowController{api: api, templates: catalog{}}
	var ref templateRef
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		ref, err = c.register(filepath.Base(path), data)
		if err != nil {
			return err
		}
	}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	if op == serveCommand {
		return c.serve(ctx, cfg, watchTasks)
	}
	kube, err := client.New(cfg, client.Options{})
	if err != nil {
		return err
	}
	c.client = kube
	key := client.ObjectKey{Namespace: api.Namespace, Name: args[2]}
	if op == "submit" {
		return submit(ctx, kube, key, ref)
	}
	who := &authn.SelfSubjectReview{}
	if err := kube.Create(ctx, who); err != nil {
		return err
	}
	return c.decide(ctx, key, args[3], args[4], who.Status.UserInfo.Username, op == "approve")
}

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "-h" || os.Args[1] == "--help") {
		fmt.Println(usage)
		return
	}
	ctrl.SetLogger(zap.New())
	if err := execute(ctrl.SetupSignalHandler(), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
