package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"ai-operator/ai"
	v1 "ai-operator/api/v1"
	"ai-operator/internal/controller"
	"ai-operator/internal/metrics"
	"ai-operator/web"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	crcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func main() {
	var namespace, httpAddress, probeAddress, metricsAddress string
	var leaderElection bool
	var memorySoak time.Duration
	var modelConcurrency int
	flag.StringVar(&namespace, "namespace", "default", "Namespace to observe and store suggestions in")
	flag.StringVar(&httpAddress, "http-address", "127.0.0.1:8081", "Suggestion API listen address")
	flag.StringVar(&probeAddress, "probe-address", ":8082", "Health probe listen address")
	flag.StringVar(&metricsAddress, "metrics-address", "127.0.0.1:8083", "Prometheus metrics listen address; 0 disables it")
	flag.BoolVar(&leaderElection, "leader-elect", true, "Use a namespace-scoped leader lease")
	flag.DurationVar(&memorySoak, "memory-soak", 10*time.Minute, "How long a memory increase must run without a new OOMKilled before it is Resolved")
	flag.IntVar(&modelConcurrency, "model-concurrency", 4, "How many root-cause questions may wait for the model at the same time")
	logOptions := zap.Options{}
	logOptions.BindFlags(flag.CommandLine)
	flag.Parse()
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&logOptions)))
	if err := run(namespace, httpAddress, probeAddress, metricsAddress, leaderElection, memorySoak, modelConcurrency); err != nil {
		ctrl.Log.Error(err, "operator stopped")
		os.Exit(1)
	}
}

func run(namespace, httpAddress, probeAddress, metricsAddress string, leaderElection bool, memorySoak time.Duration, modelConcurrency int) error {
	if namespace == "" {
		return fmt.Errorf("namespace must not be empty")
	}
	if modelConcurrency < 1 {
		return fmt.Errorf("model-concurrency must be at least 1")
	}
	config, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(config, ctrl.Options{
		Cache: cache.Options{
			DefaultNamespaces: map[string]cache.Config{namespace: {}},
			// Nothing reads them, and they are a large part of every object.
			DefaultTransform: cache.TransformStripManagedFields(),
		},
		Metrics:                 metricsserver.Options{BindAddress: metricsAddress},
		HealthProbeBindAddress:  probeAddress,
		LeaderElection:          leaderElection,
		LeaderElectionID:        "ai-operator.ai-operator.io",
		LeaderElectionNamespace: namespace,
	})
	if err != nil {
		return err
	}
	if err := v1.AddToScheme(mgr.GetScheme()); err != nil {
		return err
	}
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return err
	}
	collector := &controller.KubernetesCollector{Client: clientset}
	pod := &controller.PodReconciler{
		Client: mgr.GetClient(),
		// Uncached: the optional node-reader ClusterRole grants get only. A
		// Forbidden read means no memory change is ever proposed.
		Nodes: mgr.GetAPIReader(),
	}
	if err := ctrl.NewControllerManagedBy(mgr).
		Named("pod-detection").
		For(&corev1.Pod{}).
		Complete(pod); err != nil {
		return err
	}
	if err := ctrl.NewControllerManagedBy(mgr).
		Named("fixsuggestion-status").
		For(&v1.FixSuggestion{}).
		Complete(&controller.SuggestionReconciler{Client: mgr.GetClient()}); err != nil {
		return err
	}
	if err := ctrl.NewControllerManagedBy(mgr).
		Named("fixsuggestion-remediation").
		For(&v1.FixSuggestion{}).
		Complete(&controller.RemediationReconciler{Client: mgr.GetClient(), MemorySoak: memorySoak}); err != nil {
		return err
	}
	// The model is optional and has its own controller and queue, so a slow or
	// unreachable provider delays explanations but never detection or fixes.
	diagnosis, model := "rules", ""
	diagnoser, err := ai.DiagnoserFromEnv(os.Getenv)
	if err != nil {
		return err
	}
	if diagnoser != nil {
		diagnoser.HTTP = &http.Client{Timeout: 15 * time.Second}
		metrics.InitModel(diagnoser.Provider.Name, diagnoser.Model)
		model = diagnoser.Provider.Name + "/" + diagnoser.Model
		diagnosis = "rules+" + model
		if err := ctrl.NewControllerManagedBy(mgr).
			Named("fixsuggestion-diagnosis").
			For(&v1.FixSuggestion{}).
			// An answer takes seconds, and during an outage many containers need
			// one. Only this controller runs in parallel: it writes a field that no
			// other one reads, and the queue never runs the same suggestion twice
			// at a time.
			WithOptions(crcontroller.Options{MaxConcurrentReconciles: modelConcurrency}).
			Complete(&controller.DiagnosisReconciler{
				Client:    mgr.GetClient(),
				Live:      mgr.GetAPIReader(),
				Collector: collector,
				Model:     diagnoser,
				Provider:  diagnoser.Provider.Name,
				ModelName: diagnoser.Model,
			}); err != nil {
			return err
		}
	}
	if err := ctrlmetrics.Registry.Register(&metrics.StateCollector{
		Reader: mgr.GetClient(), Namespace: namespace, Elected: mgr.Elected(),
	}); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("ping", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("cache", func(request *http.Request) error {
		ctx, cancel := context.WithTimeout(request.Context(), 2*time.Second)
		defer cancel()
		if !mgr.GetCache().WaitForCacheSync(ctx) {
			return fmt.Errorf("resource cache is not synchronized")
		}
		return nil
	}); err != nil {
		return err
	}
	if err := mgr.Add(&web.Server{
		Address: httpAddress, Client: mgr.GetAPIReader(), Writer: mgr.GetClient(), Namespace: namespace,
		Model: model, VerifyTimeout: controller.VerifyTimeout, MemorySoak: memorySoak,
		ReadOutput: func(ctx context.Context, pod *corev1.Pod, container string) web.Output {
			return web.Output(collector.Collect(ctx, pod, container))
		},
	}); err != nil {
		return err
	}
	ctrl.Log.Info("starting advisory operator", "namespace", namespace, "diagnosis", diagnosis, "httpAddress", httpAddress)
	return mgr.Start(ctrl.SetupSignalHandler())
}
