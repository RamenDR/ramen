// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	volsyncv1alpha1 "github.com/backube/volsync/api/v1alpha1"
	csiaddonsv1alpha1 "github.com/csi-addons/kubernetes-csi-addons/api/csiaddons/v1alpha1"
	volrep "github.com/csi-addons/kubernetes-csi-addons/api/replication.storage/v1alpha1"
	// +kubebuilder:scaffold:imports
	netattdefv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	publicgroupsnapv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumegroupsnapshot/v1"
	snapv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	recipe "github.com/ramendr/recipe/api/v1alpha1"
	groupsnapv1beta1 "github.com/red-hat-storage/external-snapshotter/client/v8/apis/volumegroupsnapshot/v1beta1"
	restoresv1beta1 "github.com/stolostron/cluster-backup-operator/api/v1beta1"
	clifecyclev1alpha1 "github.com/stolostron/cluster-lifecycle-api/klusterletconfig/v1alpha1"
	plrv1 "github.com/stolostron/multicloud-operators-placementrule/pkg/apis/apps/v1"
	velero "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	uberzap "go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	"k8s.io/client-go/rest"
	virtv1 "kubevirt.io/api/core/v1"
	ocmv1 "open-cluster-management.io/api/cluster/v1"
	clusterv1alpha1 "open-cluster-management.io/api/cluster/v1alpha1"
	clrapiv1beta1 "open-cluster-management.io/api/cluster/v1beta1"
	ocmworkv1 "open-cluster-management.io/api/work/v1"
	cpcv1 "open-cluster-management.io/config-policy-controller/api/v1"
	gppv1 "open-cluster-management.io/governance-policy-propagator/api/v1"
	viewv1beta1 "open-cluster-management.io/multicloud-operators-subscription/pkg/apis/view/v1beta1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	ramendrv1alpha1 "github.com/ramendr/ramen/api/v1alpha1"
	controllers "github.com/ramendr/ramen/internal/controller"
	"github.com/ramendr/ramen/internal/controller/admission"
	argocdv1alpha1hack "github.com/ramendr/ramen/internal/controller/argocd"
	rmnutil "github.com/ramendr/ramen/internal/controller/util"
	_ "github.com/ramendr/ramen/internal/dummy"
	ramenmanager "github.com/ramendr/ramen/internal/manager"
)

var (
	scheme               = runtime.NewScheme()
	setupLog             = ctrl.Log.WithName("setup")
	metricsAddr          string
	probeAddr            string
	enableLeaderElection bool
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(ramendrv1alpha1.AddToScheme(scheme))
	// +kubebuilder:scaffold:scheme
}

func configureLogOptions() *zap.Options {
	opts := zap.Options{
		Development: true,
		ZapOpts: []uberzap.Option{
			uberzap.AddCaller(),
		},
		// Don't show stacktraces for log.Error.
		StacktraceLevel: zapcore.FatalLevel,
		TimeEncoder:     zapcore.ISO8601TimeEncoder,
	}

	return &opts
}

// bindFlags takes a list of functions that bind flags to variables.
// In addition, any ramen specific flags are bound here.
func bindFlags(bindfuncs ...func(*flag.FlagSet)) {
	flag.StringVar(&metricsAddr, "metrics-bind-address", "0.0.0.0:9289",
		"The address the metrics endpoint binds to. Use \"0\" to disable the metrics server.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081",
		"The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", true,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")

	for _, f := range bindfuncs {
		f(flag.CommandLine)
	}
}

func buildOptions(restCfg *rest.Config, ramenConfig *ramendrv1alpha1.RamenConfig,
) (*ctrl.Options, *ramendrv1alpha1.RamenConfig) {
	ctrlOptions := ctrl.Options{
		Scheme:                 scheme,
		HealthProbeBindAddress: probeAddr,
		Metrics:                controllers.MetricsServerOptions(metricsAddr),
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       controllers.LeaderElectionResourceName(controllers.ControllerType),
	}

	c, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		setupLog.Error(err, "unable to create client for reading config")
		os.Exit(1)
	}

	ramenConfig, err = controllers.CreateOrUpdateConfigMap(
		context.Background(), c, c, ramenConfig, setupLog)
	if err != nil {
		setupLog.Error(err, "unable to ensure ramen config ConfigMap exists")
		os.Exit(1)
	}

	for _, warning := range controllers.DeprecatedManagerOptionWarnings(ramenConfig, &ctrlOptions) {
		setupLog.Info(warning)
	}

	return &ctrlOptions, ramenConfig
}

func configureController() error {
	if !(controllers.ControllerType == ramendrv1alpha1.DRClusterType ||
		controllers.ControllerType == ramendrv1alpha1.DRHubType) {
		return fmt.Errorf("invalid controller type specified (%s), should be one of [%s|%s]",
			controllers.ControllerType, ramendrv1alpha1.DRHubType, ramendrv1alpha1.DRClusterType)
	}

	setupLog.Info("controller type", "type", controllers.ControllerType)

	if controllers.ControllerType == ramendrv1alpha1.DRHubType {
		utilruntime.Must(operatorsv1alpha1.AddToScheme(scheme))
		utilruntime.Must(plrv1.AddToScheme(scheme))
		utilruntime.Must(ocmworkv1.AddToScheme(scheme))
		utilruntime.Must(viewv1beta1.AddToScheme(scheme))
		utilruntime.Must(cpcv1.AddToScheme(scheme))
		utilruntime.Must(gppv1.AddToScheme(scheme))
		utilruntime.Must(argocdv1alpha1hack.AddToScheme(scheme))
		utilruntime.Must(clrapiv1beta1.AddToScheme(scheme))
		utilruntime.Must(recipe.AddToScheme(scheme))
		utilruntime.Must(ocmv1.AddToScheme(scheme))
		utilruntime.Must(clifecyclev1alpha1.AddToScheme(scheme))
		utilruntime.Must(restoresv1beta1.AddToScheme(scheme))
	} else {
		utilruntime.Must(velero.AddToScheme(scheme))
		utilruntime.Must(volrep.AddToScheme(scheme))
		utilruntime.Must(volsyncv1alpha1.AddToScheme(scheme))
		utilruntime.Must(snapv1.AddToScheme(scheme))
		utilruntime.Must(groupsnapv1beta1.AddToScheme(scheme))
		utilruntime.Must(publicgroupsnapv1.AddToScheme(scheme))
		utilruntime.Must(recipe.AddToScheme(scheme))
		utilruntime.Must(apiextensions.AddToScheme(scheme))
		utilruntime.Must(clusterv1alpha1.AddToScheme(scheme))
		utilruntime.Must(virtv1.AddToScheme(scheme))
		utilruntime.Must(csiaddonsv1alpha1.AddToScheme(scheme))
		utilruntime.Must(netattdefv1.AddToScheme(scheme))
	}

	return nil
}

func setupReconcilers(mgr ctrl.Manager, ramenConfig *ramendrv1alpha1.RamenConfig) {
	if controllers.ControllerType == ramendrv1alpha1.DRHubType {
		setupAdmissionPolicy(mgr, admission.DRPCPolicy)
		setupReconcilersHub(mgr, ramenConfig)
	}

	if controllers.ControllerType == ramendrv1alpha1.DRClusterType {
		setupAdmissionPolicy(mgr, admission.DRClusterPolicy)
		setupReconcilersCluster(mgr, ramenConfig)
	}
}

func setupReconcilersCluster(mgr ctrl.Manager, ramenConfig *ramendrv1alpha1.RamenConfig) {
	if err := (&controllers.ProtectedVolumeReplicationGroupListReconciler{
		Client:         mgr.GetClient(),
		Scheme:         mgr.GetScheme(),
		APIReader:      mgr.GetAPIReader(),
		ObjStoreGetter: controllers.S3ObjectStoreGetter(),
		Log:            ctrl.Log.WithName("pvrgl"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ProtectedVolumeReplicationGroupList")
		os.Exit(1)
	}

	// Index fields that are required for VSHandler
	if err := rmnutil.IndexFieldsForVSHandler(context.Background(), mgr.GetFieldIndexer()); err != nil {
		setupLog.Error(err, "unable to index fields for controller", "controller", "VolumeReplicationGroup")
		os.Exit(1)
	}

	if err := (&controllers.VolumeReplicationGroupReconciler{
		Client:         mgr.GetClient(),
		APIReader:      mgr.GetAPIReader(),
		Log:            ctrl.Log.WithName("vrg"),
		ObjStoreGetter: controllers.S3ObjectStoreGetter(),
		Scheme:         mgr.GetScheme(),
	}).SetupWithManager(mgr, ramenConfig); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "VolumeReplicationGroup")
		os.Exit(1)
	}

	if err := (&controllers.DRClusterConfigReconciler{
		Client:    mgr.GetClient(),
		Scheme:    mgr.GetScheme(),
		Log:       ctrl.Log.WithName("drcc"),
		APIReader: mgr.GetAPIReader(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "DRClusterConfig")
		os.Exit(1)
	}

	if !ramenConfig.VolSync.Disabled {
		setupLog.Info("VolSync enabled, setup ReplicationGroupSource and ReplicationGroupDestination controllers")

		if err := (&controllers.ReplicationGroupDestinationReconciler{
			Client: mgr.GetClient(),
			Scheme: mgr.GetScheme(),
			Log:    ctrl.Log.WithName("rgd"),
		}).SetupWithManager(mgr, ramenConfig); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "ReplicationGroupDestination")
			os.Exit(1)
		}

		if err := (&controllers.ReplicationGroupSourceReconciler{
			Client:    mgr.GetClient(),
			APIReader: mgr.GetAPIReader(),
			Scheme:    mgr.GetScheme(),
			Log:       ctrl.Log.WithName("rgs"),
		}).SetupWithManager(mgr, ramenConfig); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "ReplicationGroupSource")
			os.Exit(1)
		}
	}
}

// setupAdmissionPolicy keeps an admission policy in place that lets only users
// with cluster-wide permissions on the policy's resources write them. This
// stops namespace admins and editors, who may get access to Ramen resources
// through OLM role aggregation, from directing the operators at other
// namespaces or clusters. Setting admissionPolicy.disabled in the Ramen config
// removes the policy.
func setupAdmissionPolicy(mgr ctrl.Manager, policy admission.Policy) {
	// Uncached, so the operator needs no list or watch access to admission
	// policies.
	c, err := client.New(mgr.GetConfig(), client.Options{Scheme: mgr.GetScheme(), Mapper: mgr.GetRESTMapper()})
	if err != nil {
		setupLog.Error(err, "unable to create client for admission policy", "name", policy.Name)
		os.Exit(1)
	}

	if err := mgr.Add(&admission.PolicyEnforcer{
		Policy: policy,
		Client: c,
		Log:    ctrl.Log.WithName("admission"),
		Disabled: func(ctx context.Context) (bool, error) {
			_, ramenConfig, err := controllers.ConfigMapGet(ctx, mgr.GetAPIReader())
			if err != nil {
				return false, err
			}

			return ramenConfig.AdmissionPolicy.Disabled, nil
		},
	}); err != nil {
		setupLog.Error(err, "unable to add admission policy enforcer", "name", policy.Name)
		os.Exit(1)
	}
}

func setupReconcilersHub(mgr ctrl.Manager, ramenConfig *ramendrv1alpha1.RamenConfig) {
	// Initialize all DR telemetry series to 0, so that a present-but-zero
	// series distinguishes an idle hub from an absent operator
	controllers.InitDRTelemetryMetrics()

	if err := (&controllers.DRPolicyReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Log:       ctrl.Log.WithName("drp"),
		Scheme:    mgr.GetScheme(),
		MCVGetter: rmnutil.ManagedClusterViewGetterImpl{
			Client:    mgr.GetClient(),
			APIReader: mgr.GetAPIReader(),
		},
		ObjectStoreGetter: controllers.S3ObjectStoreGetter(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "DRPolicy")
		os.Exit(1)
	}

	if err := (&controllers.DRClusterReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Log:       ctrl.Log.WithName("drc"),
		Scheme:    mgr.GetScheme(),
		MCVGetter: rmnutil.ManagedClusterViewGetterImpl{
			Client:    mgr.GetClient(),
			APIReader: mgr.GetAPIReader(),
		},
		ObjectStoreGetter: controllers.S3ObjectStoreGetter(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "DRCluster")
		os.Exit(1)
	}

	if err := (&controllers.DRPlacementControlReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Log:       ctrl.Log.WithName("drpc"),
		MCVGetter: rmnutil.ManagedClusterViewGetterImpl{
			Client:    mgr.GetClient(),
			APIReader: mgr.GetAPIReader(),
		},
		Scheme:         mgr.GetScheme(),
		Callback:       func(string, string) {},
		ObjStoreGetter: controllers.S3ObjectStoreGetter(),
	}).SetupWithManager(mgr, ramenConfig); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "DRPlacementControl")
		os.Exit(1)
	}
}

func main() {
	if os.Getenv("PVC_INIT") == "true" {
		runPVCInit()
		os.Exit(0)
	}

	logOpts := configureLogOptions()
	bindFlags(logOpts.BindFlags)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(logOpts)))

	ramenConfig := controllers.LoadControllerConfig(setupLog)

	restCfg := ctrl.GetConfigOrDie()

	if err := configureController(); err != nil {
		setupLog.Error(err, "unable to configure controller")
		os.Exit(1)
	}

	ctrlOptions, ramenConfig := buildOptions(restCfg, ramenConfig)

	mgr, err := ramenmanager.NewManager(restCfg, *ctrlOptions, controllers.ControllerType,
		ramenConfig.KubeObjectProtection.VeleroNamespaceName)
	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	setupReconcilers(mgr, ramenConfig)

	// +kubebuilder:scaffold:builder
	if err := mgr.AddHealthzCheck("health", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}

	if err := mgr.AddReadyzCheck("check", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")

	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func runPVCInit() {
	mountPath := os.Getenv("PVC_MOUNT_PATH")
	if mountPath == "" {
		fatal("PVC_MOUNT_PATH must be set when PVC_INIT=true")
	}

	for {
		//nolint:gosec // G703: PVC_MOUNT_PATH is set by the operator, not external input
		if _, err := os.Stat(mountPath); err == nil {
			return
		}

		time.Sleep(1 * time.Second)
	}
}

func fatal(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	os.Exit(1)
}
