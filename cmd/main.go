// Command manager runs the preview-env-operator.
package main

import (
	"flag"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	previewv1 "github.com/EsmeAbha/k8s-preview-environments-operator/api/v1alpha1"
	"github.com/EsmeAbha/k8s-preview-environments-operator/internal/controller"
)

func main() {
	var (
		metricsAddr, probeAddr string
		leaderElect            bool
		cfg                    controller.Config
	)
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "Address for the Prometheus /metrics endpoint. \"0\" turns it off.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Address for /healthz and /readyz.")
	flag.BoolVar(&leaderElect, "leader-elect", true, "Use a Lease so only one replica reconciles at a time.")
	flag.StringVar(&cfg.PreviewDomain, "preview-domain", "preview.example.com", "Parent domain of preview hosts.")
	flag.StringVar(&cfg.IngressClassName, "ingress-class", "nginx", "IngressClass for preview Ingresses.")
	flag.StringVar(&cfg.IngressNamespace, "ingress-namespace", "ingress-nginx", "Namespace of the ingress controller; the only one allowed to reach preview pods.")
	flag.IntVar(&cfg.MaxEnvironments, "max-preview-envs", 20, "Cluster-wide limit on preview environments. 0 means no limit.")
	opts := zap.Options{}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	log := ctrl.Log.WithName("setup")

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(previewv1.AddToScheme(scheme))

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Cache:                  controller.CacheOptions(),
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       "preview-env-operator.preview.esmeabha.dev",
		// Give the Lease up on shutdown, so a rolling update hands over in seconds instead of
		// waiting for the lease to time out. Safe because the process exits right after.
		LeaderElectionReleaseOnCancel: true,
		GracefulShutdownTimeout:       ptrDuration(30 * time.Second),
	})
	if err != nil {
		log.Error(err, "unable to create manager")
		os.Exit(1)
	}

	r := &controller.PreviewEnvironmentReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Recorder:  mgr.GetEventRecorder("preview-env-operator"),
		Config:    cfg,
	}
	if err := r.SetupWithManager(mgr); err != nil {
		log.Error(err, "unable to set up controller")
		os.Exit(1)
	}
	metrics.Registry.MustRegister(controller.NewPhaseCollector(mgr.GetClient()))

	utilruntime.Must(mgr.AddHealthzCheck("healthz", healthz.Ping))
	utilruntime.Must(mgr.AddReadyzCheck("readyz", healthz.Ping))

	log.Info("starting manager", "previewDomain", cfg.PreviewDomain, "maxPreviewEnvs", cfg.MaxEnvironments)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		log.Error(err, "manager stopped with an error")
		os.Exit(1)
	}
}

func ptrDuration(d time.Duration) *time.Duration { return &d }
