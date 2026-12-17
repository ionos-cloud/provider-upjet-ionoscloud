/*
Copyright 2021 Upbound Inc.
*/

package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	xpcontroller "github.com/crossplane/crossplane-runtime/v2/pkg/controller"
	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/gate"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/ratelimiter"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/customresourcesgate"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/statemetrics"
	xpextv1alpha1 "github.com/crossplane/crossplane/apis/v2/apiextensions/v1alpha1"
	tjcontroller "github.com/crossplane/upjet/v2/pkg/controller"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	"github.com/ionos-cloud/terraform-provider-ionoscloud/v6/xpprovider"
	"github.com/pkg/errors"
	"gopkg.in/alecthomas/kingpin.v2"
	authv1 "k8s.io/api/authorization/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	resolverapis "github.com/ionos-cloud/provider-upjet-ionoscloud/internal/apis"

	clusterapis "github.com/ionos-cloud/provider-upjet-ionoscloud/apis/cluster"
	namespacedapis "github.com/ionos-cloud/provider-upjet-ionoscloud/apis/namespaced"
	"github.com/ionos-cloud/provider-upjet-ionoscloud/config"
	"github.com/ionos-cloud/provider-upjet-ionoscloud/internal/clients"
	clustercontroller "github.com/ionos-cloud/provider-upjet-ionoscloud/internal/controller/cluster"
	namespacedcontroller "github.com/ionos-cloud/provider-upjet-ionoscloud/internal/controller/namespaced"
	"github.com/ionos-cloud/provider-upjet-ionoscloud/internal/features"
)

const (
	terraformProviderModule = "github.com/ionos-cloud/terraform-provider-ionoscloud/v6"
	safeStartWaitTimeout    = 3 * time.Minute
	safeStartPollInterval   = 5 * time.Second
)

// compiledProviderVersion returns the version (without the "v" prefix) of the
// terraform-provider-ionoscloud module linked into this binary, or "unknown"
// if the build info is unavailable.
func compiledProviderVersion() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	for _, dep := range bi.Deps {
		if dep.Path != terraformProviderModule {
			continue
		}
		if dep.Replace != nil && dep.Replace.Version != "" {
			dep = dep.Replace
		}
		return strings.TrimPrefix(dep.Version, "v")
	}
	return "unknown"
}

func main() {
	var (
		app                     = kingpin.New(filepath.Base(os.Args[0]), "Terraform based Crossplane provider for Artifactory").DefaultEnvars()
		debug                   = app.Flag("debug", "Run with debug logging.").Short('d').Bool()
		syncPeriod              = app.Flag("sync", "Controller manager sync period such as 300ms, 1.5h, or 2h45m").Short('s').Default("1h").Duration()
		pollInterval            = app.Flag("poll", "Poll interval controls how often an individual resource should be checked for drift.").Default("10m").Duration()
		pollStateMetricInterval = app.Flag("poll-state-metric", "State metric recording interval").Default("5s").Duration()
		leaderElection          = app.Flag("leader-election", "Use leader election for the controller manager.").Short('l').Default("false").OverrideDefaultFromEnvar("LEADER_ELECTION").Bool()
		maxReconcileRate        = app.Flag("max-reconcile-rate", "The global maximum rate per second at which resources may be checked for drift from the desired state.").Default("10").Int()

		// No Terraform/OpenTofu CLI runs (all resources are reconciled in-process), so this
		// is only reported in the User-Agent. Default to upjet's own no-fork marker (the same
		// value upjet sends for Plugin Framework resources) instead of a fake CLI version.
		terraformVersion = app.Flag("terraform-version", "Value reported as the Terraform version in API User-Agents. No Terraform/OpenTofu CLI is used.").Envar("TERRAFORM_VERSION").Default("crossTF000").String()
		providerSource   = app.Flag("terraform-provider-source", "Terraform provider source.").Envar("TERRAFORM_PROVIDER_SOURCE").Default("ionos-cloud/ionoscloud").String()
		// Defaults to the terraform-provider-ionoscloud module version compiled into this
		// binary (from go.mod), so the version reported in User-Agents cannot drift.
		providerVersion = app.Flag("terraform-provider-version", "Terraform provider version reported in API User-Agents. Defaults to the version compiled in.").Envar("TERRAFORM_PROVIDER_VERSION").Default(compiledProviderVersion()).String()

		enableManagementPolicies = app.Flag("enable-management-policies", "Enable support for Management Policies.").Default("true").Envar("ENABLE_MANAGEMENT_POLICIES").Bool()
	)
	*debug = true
	kingpin.MustParse(app.Parse(os.Args[1:]))

	zl := zap.New(zap.UseDevMode(*debug))
	log := logging.NewLogrLogger(zl.WithName("provider-upjet-ionoscloud"))
	if *debug {
		// The controller-runtime runs with a no-op logger by default. It is
		// *very* verbose even at info level, so we only provide it a real
		// logger when we're running in debug mode.
		ctrl.SetLogger(zl)
	} else {
		// explicitly provide a no-op logger by default, otherwise controller-runtime gives a warning
		ctrl.SetLogger(zap.New(zap.WriteTo(io.Discard)))
	}

	log.Debug("Starting", "sync-period", syncPeriod.String(), "poll-interval", pollInterval.String(), "max-reconcile-rate", *maxReconcileRate)

	cfg, err := ctrl.GetConfig()
	kingpin.FatalIfError(err, "Cannot get API server rest config")

	// Registered before the manager is created so that the CRD cache options below apply.
	kingpin.FatalIfError(apiextensionsv1.AddToScheme(clientgoscheme.Scheme), "Cannot add CustomResourceDefinition APIs to scheme")

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:           clientgoscheme.Scheme,
		LeaderElection:   *leaderElection,
		LeaderElectionID: "crossplane-leader-election-provider-upjet-ionoscloud",
		Cache: cache.Options{
			SyncPeriod: syncPeriod,
			// The safe-start CRD gate caches every CRD in the cluster, but only needs
			// their names, versions and conditions.
			ByObject: map[client.Object]cache.ByObject{
				&apiextensionsv1.CustomResourceDefinition{}: {Transform: customresourcesgate.TransformStripCRDSchema},
			},
		},
		LeaderElectionResourceLock: resourcelock.LeasesResourceLock,
		LeaseDuration:              func() *time.Duration { d := 60 * time.Second; return &d }(),
		RenewDeadline:              func() *time.Duration { d := 50 * time.Second; return &d }(),
	})
	kingpin.FatalIfError(err, "Cannot create controller manager")
	kingpin.FatalIfError(clusterapis.AddToScheme(mgr.GetScheme()), "Cannot add cluster scoped AWS APIs to scheme")
	kingpin.FatalIfError(resolverapis.BuildScheme(clusterapis.AddToSchemes), "Cannot register cluster scoped AWS APIs with the API resolver's runtime scheme")
	kingpin.FatalIfError(namespacedapis.AddToScheme(mgr.GetScheme()), "Cannot add namespaced AWS APIs to scheme")
	kingpin.FatalIfError(resolverapis.BuildScheme(namespacedapis.AddToSchemes), "Cannot register namespaced AWS APIs with the API resolver's runtime scheme")

	metricRecorder := managed.NewMRMetricRecorder()
	stateMetrics := statemetrics.NewMRStateMetrics()

	metrics.Registry.MustRegister(metricRecorder)
	metrics.Registry.MustRegister(stateMetrics)

	fwprovider, sdkprovider := xpprovider.GetProvider()
	clusterProvider, err := config.GetProvider(fwprovider, sdkprovider, false)
	kingpin.FatalIfError(err, "Cannot get cluster terraform provider configuration")
	//
	// Cluster scoped configuration
	//
	clusterOptions := tjcontroller.Options{
		Options: xpcontroller.Options{
			Logger:                  log,
			GlobalRateLimiter:       ratelimiter.NewGlobal(*maxReconcileRate),
			PollInterval:            *pollInterval,
			MaxConcurrentReconciles: *maxReconcileRate,
			Features:                &feature.Flags{},
			MetricOptions: &xpcontroller.MetricOptions{
				PollStateMetricInterval: *pollStateMetricInterval,
				MRMetrics:               metricRecorder,
				MRStateMetrics:          stateMetrics,
			},
		},
		OperationTrackerStore: tjcontroller.NewOperationStore(log),
		Provider:              clusterProvider,
		// use the following WorkspaceStoreOption to enable the shared gRPC mode
		// terraform.WithProviderRunner(terraform.NewSharedProvider(log, os.Getenv("TERRAFORM_NATIVE_PROVIDER_PATH"), terraform.WithNativeProviderArgs("-debuggable")))
		WorkspaceStore: terraform.NewWorkspaceStore(log),
		SetupFn:        clients.TerraformSetupBuilder(*terraformVersion, *providerSource, *providerVersion, clusterProvider.TerraformPluginFrameworkProvider),
	}

	namespacedProvider, err := config.GetProviderNamespaced(fwprovider, sdkprovider, false)
	kingpin.FatalIfError(err, "Cannot get namespaced terraform provider configuration")
	//
	// Namespaced configuration
	//
	namespacedOptions := tjcontroller.Options{
		Options: xpcontroller.Options{
			Logger:                  log,
			GlobalRateLimiter:       ratelimiter.NewGlobal(*maxReconcileRate),
			PollInterval:            *pollInterval,
			MaxConcurrentReconciles: *maxReconcileRate,
			Features:                &feature.Flags{},
			MetricOptions: &xpcontroller.MetricOptions{
				PollStateMetricInterval: *pollStateMetricInterval,
				MRMetrics:               metricRecorder,
				MRStateMetrics:          stateMetrics,
			},
		},
		OperationTrackerStore: tjcontroller.NewOperationStore(log),
		Provider:              namespacedProvider,
		// use the following WorkspaceStoreOption to enable the shared gRPC mode
		// terraform.WithProviderRunner(terraform.NewSharedProvider(log, os.Getenv("TERRAFORM_NATIVE_PROVIDER_PATH"), terraform.WithNativeProviderArgs("-debuggable")))
		WorkspaceStore: terraform.NewWorkspaceStore(log),
		SetupFn:        clients.TerraformSetupBuilder(*terraformVersion, *providerSource, *providerVersion, namespacedProvider.TerraformPluginFrameworkProvider),
	}

	if *enableManagementPolicies {
		clusterOptions.Features.Enable(features.EnableBetaManagementPolicies)
		namespacedOptions.Features.Enable(features.EnableBetaManagementPolicies)
		log.Info("Beta feature enabled", "flag", features.EnableBetaManagementPolicies)
	}

	ctx, cancel := context.WithTimeout(context.Background(), safeStartWaitTimeout)
	canSafeStart, err := safeStartEnabled(ctx, mgr.GetClient(), mgr.GetRESTMapper(), log, safeStartPollInterval)
	cancel()
	kingpin.FatalIfError(err, "Cannot check whether the provider can watch CustomResourceDefinitions")
	if canSafeStart {
		log.Info("Safe-start enabled: each controller starts once the CRD of its kind is established")
		crdGate := new(gate.Gate[schema.GroupVersionKind])
		clusterOptions.Gate = crdGate
		namespacedOptions.Gate = crdGate
		kingpin.FatalIfError(customresourcesgate.Setup(mgr, xpcontroller.Options{Logger: log, Gate: crdGate}), "Cannot setup CRD gate")
		kingpin.FatalIfError(clustercontroller.SetupGated(mgr, clusterOptions), "Cannot setup cluster scoped controllers")
		kingpin.FatalIfError(namespacedcontroller.SetupGated(mgr, namespacedOptions), "Cannot setup namespaced controllers")
	} else {
		log.Info("Safe-start disabled: the provider is not allowed to watch CustomResourceDefinitions, starting all controllers")
		kingpin.FatalIfError(clustercontroller.Setup(mgr, clusterOptions), "Cannot setup cluster scoped controllers")
		kingpin.FatalIfError(namespacedcontroller.Setup(mgr, namespacedOptions), "Cannot setup namespaced controllers")
	}
	kingpin.FatalIfError(mgr.Start(ctrl.SetupSignalHandler()), "Cannot start controller manager")
}

// safeStartEnabled reports whether the provider may watch CRDs. Crossplane v2 grants that to safe-start providers but
// may start their pod first, so it is awaited there; Crossplane v1 (no ManagedResourceDefinition API) never grants it.
func safeStartEnabled(ctx context.Context, c client.Client, mapper meta.RESTMapper, log logging.Logger, interval time.Duration) (bool, error) {
	allowed, err := canWatchCRDs(ctx, c)
	if err != nil || allowed {
		return allowed, err
	}
	mrd := schema.GroupKind{Group: xpextv1alpha1.Group, Kind: xpextv1alpha1.ManagedResourceDefinitionKind}
	if _, err := mapper.RESTMapping(mrd); err != nil {
		if meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, errors.Wrap(err, "cannot discover the ManagedResourceDefinition API")
	}
	log.Info("Waiting for Crossplane to allow the provider to watch CustomResourceDefinitions")
	err = wait.PollUntilContextCancel(ctx, interval, false, func(ctx context.Context) (bool, error) {
		return canWatchCRDs(ctx, c)
	})
	if wait.Interrupted(err) {
		return false, nil
	}
	return err == nil, err
}

func canWatchCRDs(ctx context.Context, c client.Client) (bool, error) {
	for _, verb := range []string{"get", "list", "watch"} {
		sar := &authv1.SelfSubjectAccessReview{
			Spec: authv1.SelfSubjectAccessReviewSpec{
				ResourceAttributes: &authv1.ResourceAttributes{
					Group:    apiextensionsv1.GroupName,
					Resource: "customresourcedefinitions",
					Verb:     verb,
				},
			},
		}
		if err := c.Create(ctx, sar); err != nil {
			return false, errors.Wrapf(err, "cannot create SelfSubjectAccessReview for verb %q", verb)
		}
		if !sar.Status.Allowed {
			return false, nil
		}
	}
	return true, nil
}
