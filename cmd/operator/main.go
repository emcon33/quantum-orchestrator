// The operator entrypoint. Sets up the controller-runtime manager,
// registers all CRDs and controllers, and starts the reconcile loops.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sync"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	quantumv1alpha1 "github.com/quantum-orchestrator/quantum-orchestrator/api/v1alpha1"
	"github.com/quantum-orchestrator/quantum-orchestrator/internal/adapter"
	"github.com/quantum-orchestrator/quantum-orchestrator/internal/controller"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(quantumv1alpha1.AddToScheme(scheme))
}

func main() {
	var metricsAddr string
	var probeAddr string
	var enableLeaderElection bool

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. Recommended for HA deployments.")
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseDevMode(true)))

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "quantum-orchestrator.leader",
	})
	if err != nil {
		setupLog.Error(err, "unable to create manager")
		os.Exit(1)
	}

	// Register controllers
	if err = (&controller.QuantumJobReconciler{
		Client:        mgr.GetClient(),
		ProviderCache: newProviderCache(mgr.GetClient()),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "QuantumJob")
		os.Exit(1)
	}

	// Health checks
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting quantum orchestrator manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// providerCache satisfies controller.ProviderCache: it resolves a provider
// adapter by name for a given namespace.
type providerCache interface {
	Get(ctx context.Context, name string, namespace string) (adapter.Provider, error)
}

// simpleProviderCache resolves credentials from a Kubernetes Secret (referenced
// by a QuantumProviderBinding in the job's namespace) and caches the resulting
// adapter instance per namespace/provider.
type simpleProviderCache struct {
	client client.Client
	mu     sync.Mutex
	byKey  map[string]adapter.Provider
}

func newProviderCache(c client.Client) providerCache {
	return &simpleProviderCache{client: c, byKey: map[string]adapter.Provider{}}
}

func (s *simpleProviderCache) Get(ctx context.Context, name, namespace string) (adapter.Provider, error) {
	key := namespace + "/" + name

	s.mu.Lock()
	if p, ok := s.byKey[key]; ok {
		s.mu.Unlock()
		return p, nil
	}
	s.mu.Unlock()

	creds, err := s.resolveCredentials(ctx, name, namespace)
	if err != nil {
		return nil, err
	}

	p, err := adapter.New(name, creds)
	if err != nil {
		return nil, fmt.Errorf("provider %q: %w", name, err)
	}

	s.mu.Lock()
	s.byKey[key] = p
	s.mu.Unlock()
	return p, nil
}

func (s *simpleProviderCache) resolveCredentials(ctx context.Context, name, namespace string) (map[string]string, error) {
	bindings := &quantumv1alpha1.QuantumProviderBindingList{}
	if err := s.client.List(ctx, bindings, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list QuantumProviderBinding in %s: %w", namespace, err)
	}

	for i := range bindings.Items {
		b := &bindings.Items[i]
		secretName := b.Spec.Credential.SecretRef.Name
		if secretName == "" {
			continue
		}
		secret := &v1.Secret{}
		if err := s.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: secretName}, secret); err != nil {
			return nil, fmt.Errorf("read credential secret %q in %s: %w", secretName, namespace, err)
		}
		creds := make(map[string]string, len(secret.Data))
		for k, val := range secret.Data {
			creds[k] = string(val)
		}
		return creds, nil
	}

	return nil, fmt.Errorf("no QuantumProviderBinding with a credential Secret found for provider %q in namespace %q", name, namespace)
}
