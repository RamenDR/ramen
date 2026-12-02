// SPDX-FileCopyrightText: The RamenDR authors
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	operatorsv1alpha1 "github.com/operator-framework/api/pkg/operators/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	ramendrv1alpha1 "github.com/ramendr/ramen/api/v1alpha1"
)

// ramenOperatorTestNamespace is the POD_NAMESPACE the operator runs in.
const ramenOperatorTestNamespace = "ramen-system"

// errSubscriptionList stands in for a transient List failure,
// errNoSubscriptionCRD for the Subscription kind being absent, as on a cluster
// without OLM.
var (
	errSubscriptionList  = errors.New("subscription list failed")
	errNoSubscriptionCRD = &meta.NoKindMatchError{
		GroupKind: operatorsv1alpha1.SchemeGroupVersion.WithKind("Subscription").GroupKind(),
	}
)

// drClusterOperatorFields are the ConfigMap fields the hub derives from its
// OLM Subscription.
type drClusterOperatorFields struct {
	channel, pkg, namespace, catalog, catalogNamespace, csv string
}

type configMapSubscriptionCase struct {
	name             string
	controllerType   ramendrv1alpha1.ControllerType
	existing         *ramendrv1alpha1.RamenConfig
	withSubscription bool
	listErr          error
	wantErr          bool
	want             drClusterOperatorFields
}

func TestApplyDrClusterOperatorFromSubscription(t *testing.T) {
	tests := []struct {
		name        string
		namespace   string
		pkg         string
		startingCSV string
		currentCSV  string
		wantPackage string
		wantCSV     string
	}{
		{
			name:        "upstream",
			namespace:   "ramen-system",
			pkg:         "ramen-hub-operator",
			startingCSV: "ramen-hub-operator.v0.0.1",
			currentCSV:  "ramen-hub-operator.v0.1.0",
			wantPackage: "ramen-dr-cluster-operator",
			wantCSV:     "ramen-dr-cluster-operator.v0.1.0",
		},
		{
			name:        "upstream without current CSV",
			namespace:   "ramen-system",
			pkg:         "ramen-hub-operator",
			startingCSV: "ramen-hub-operator.v0.1.0",
			wantPackage: "ramen-dr-cluster-operator",
			wantCSV:     "ramen-dr-cluster-operator.v0.1.0",
		},
		{
			name:        "openshift",
			namespace:   openshiftOperatorsNamespace,
			pkg:         "odr-hub-operator",
			startingCSV: "odr-hub-operator.v4.20.0",
			currentCSV:  "odr-hub-operator.v4.20.1",
			wantPackage: "odr-cluster-operator",
			wantCSV:     "odr-cluster-operator.v4.20.1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sub := &operatorsv1alpha1.Subscription{
				ObjectMeta: metav1.ObjectMeta{Namespace: tt.namespace},
				Spec: &operatorsv1alpha1.SubscriptionSpec{
					Package:                tt.pkg,
					Channel:                "alpha",
					CatalogSource:          "ramen-catalog",
					CatalogSourceNamespace: "olm",
					StartingCSV:            tt.startingCSV,
				},
				Status: operatorsv1alpha1.SubscriptionStatus{CurrentCSV: tt.currentCSV},
			}
			cfg := &ramendrv1alpha1.RamenConfig{}

			applyDrClusterOperatorFromSubscription(sub, cfg)

			dco := cfg.DrClusterOperator
			if dco.PackageName != tt.wantPackage {
				t.Errorf("PackageName = %q, want %q", dco.PackageName, tt.wantPackage)
			}

			if dco.ClusterServiceVersionName != tt.wantCSV {
				t.Errorf("ClusterServiceVersionName = %q, want %q", dco.ClusterServiceVersionName, tt.wantCSV)
			}

			if dco.ChannelName != "alpha" || dco.CatalogSourceName != "ramen-catalog" ||
				dco.CatalogSourceNamespaceName != "olm" {
				t.Errorf("channel/catalog not copied from subscription: %+v", dco)
			}
		})
	}
}

func TestAppliedManifestWorkEvictionGracePeriodOrDefault(t *testing.T) {
	tests := []struct {
		name       string
		configured string
		want       string
	}{
		{"unset gives default", "", DefaultAppliedManifestWorkEvictionGracePeriod},
		{"configured value is used", "90m", "90m"},
		{"combined units are accepted", "1h30m", "1h30m"},
		{"INFINITE is accepted", "INFINITE", "INFINITE"},
		{"number without unit falls back", "24", DefaultAppliedManifestWorkEvictionGracePeriod},
		{"unsupported unit falls back", "1d", DefaultAppliedManifestWorkEvictionGracePeriod},
		{"lowercase infinite falls back", "infinite", DefaultAppliedManifestWorkEvictionGracePeriod},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &ramendrv1alpha1.RamenConfig{}
			cfg.HubRecovery.AppliedManifestWorkEvictionGracePeriod = tt.configured

			if got := appliedManifestWorkEvictionGracePeriodOrDefault(cfg); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCreateOrUpdateConfigMapSubscriptionLookup(t *testing.T) {
	const namespace = ramenOperatorTestNamespace

	savedControllerType := ControllerType

	t.Cleanup(func() { ControllerType = savedControllerType })
	t.Setenv("POD_NAMESPACE", namespace)

	populated := &ramendrv1alpha1.RamenConfig{}
	populated.DrClusterOperator.ChannelName = "stable"
	populated.DrClusterOperator.PackageName = "ramen-dr-cluster-operator"
	populated.DrClusterOperator.NamespaceName = namespace
	populated.DrClusterOperator.CatalogSourceName = "old-catalog"
	populated.DrClusterOperator.CatalogSourceNamespaceName = "olm"
	populated.DrClusterOperator.ClusterServiceVersionName = "ramen-dr-cluster-operator.v0.0.1"

	defaults := drClusterOperatorFields{
		channel:          drClusterOperatorChannelNameDefault,
		pkg:              drClusterOperatorPackageNameDefault,
		namespace:        namespace,
		catalog:          drClusterOperatorCatalogSourceNameDefault,
		catalogNamespace: namespace,
		csv:              drClusterOperatorClusterServiceVersionNameDefault,
	}
	// A config the admin filled in part: the defaults complete it.
	partial := &ramendrv1alpha1.RamenConfig{}
	partial.DrClusterOperator.ChannelName = "stable"

	completed := defaults
	completed.channel = "stable"

	// A found Subscription replaces all six fields, including namespace, which
	// it does not carry outside OpenShift.
	fromSubscription := drClusterOperatorFields{
		channel:          "alpha",
		pkg:              "ramen-dr-cluster-operator",
		catalog:          "ramen-catalog",
		catalogNamespace: "olm",
		csv:              "ramen-dr-cluster-operator.v0.1.0",
	}

	cases := []configMapSubscriptionCase{
		{
			name:             "hub copies the fields from the subscription",
			controllerType:   ramendrv1alpha1.DRHubType,
			existing:         populated,
			withSubscription: true,
			want:             fromSubscription,
		},
		{
			// The only case where desired and fromSubscription are the same
			// object, as CreateOrUpdateConfigMap passes them on the create path.
			name:             "hub copies the fields when the configmap is created",
			controllerType:   ramendrv1alpha1.DRHubType,
			withSubscription: true,
			want:             fromSubscription,
		},
		{
			name:           "hub keeps the existing fields when no subscription is found",
			controllerType: ramendrv1alpha1.DRHubType,
			existing:       populated,
			want:           subscriptionFields(populated),
		},
		{
			name:           "hub stores the defaults when the fields are blank",
			controllerType: ramendrv1alpha1.DRHubType,
			existing:       &ramendrv1alpha1.RamenConfig{},
			want:           defaults,
		},
		{
			name:           "hub stores the defaults when the configmap is created",
			controllerType: ramendrv1alpha1.DRHubType,
			want:           defaults,
		},
		{
			name:           "hub completes a partial config when no subscription is found",
			controllerType: ramendrv1alpha1.DRHubType,
			existing:       partial,
			want:           completed,
		},
		{
			name:           "hub keeps the existing fields when the list fails",
			controllerType: ramendrv1alpha1.DRHubType,
			existing:       populated,
			listErr:        errSubscriptionList,
			want:           subscriptionFields(populated),
		},
		{
			// Blanks are not filled here: the hub cannot tell whether a
			// Subscription would have supplied them.
			name:           "hub keeps a partial config as is when the list fails",
			controllerType: ramendrv1alpha1.DRHubType,
			existing:       partial,
			listErr:        errSubscriptionList,
			want:           drClusterOperatorFields{channel: "stable"},
		},
		{
			name:           "hub fails when the fields are blank and the list fails",
			controllerType: ramendrv1alpha1.DRHubType,
			existing:       &ramendrv1alpha1.RamenConfig{},
			listErr:        errSubscriptionList,
			wantErr:        true,
		},
		{
			name:           "hub fails when the configmap is missing and the list fails",
			controllerType: ramendrv1alpha1.DRHubType,
			listErr:        errSubscriptionList,
			wantErr:        true,
		},
		{
			name:           "hub stores the defaults when the subscription CRD is absent",
			controllerType: ramendrv1alpha1.DRHubType,
			existing:       &ramendrv1alpha1.RamenConfig{},
			listErr:        errNoSubscriptionCRD,
			want:           defaults,
		},
		{
			name:           "dr cluster does not apply local defaults",
			controllerType: ramendrv1alpha1.DRClusterType,
			existing:       &ramendrv1alpha1.RamenConfig{},
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			runConfigMapSubscriptionCase(t, namespace, tt)
		})
	}
}

func runConfigMapSubscriptionCase(t *testing.T, namespace string, tt configMapSubscriptionCase) {
	t.Helper()

	ControllerType = tt.controllerType
	fakeClient := configMapFakeClient(t, namespace, tt)

	_, err := CreateOrUpdateConfigMap(
		context.Background(), fakeClient, fakeClient, DefaultRamenConfig(tt.controllerType), logr.Discard(),
	)
	if tt.wantErr {
		if !errors.Is(err, tt.listErr) {
			t.Fatalf("err = %v, want the subscription list error %v", err, tt.listErr)
		}

		return
	}

	if err != nil {
		t.Fatal(err)
	}

	configMap := &corev1.ConfigMap{}

	key := types.NamespacedName{Namespace: namespace, Name: ramenOperatorConfigMapName()}
	if err := fakeClient.Get(context.Background(), key, configMap); err != nil {
		t.Fatal(err)
	}

	stored := &ramendrv1alpha1.RamenConfig{}
	if err := yaml.Unmarshal([]byte(configMap.Data[ConfigMapRamenConfigKeyName]), stored); err != nil {
		t.Fatal(err)
	}

	if got := subscriptionFields(stored); got != tt.want {
		t.Errorf("drClusterOperator = %+v, want %+v", got, tt.want)
	}
}

func subscriptionFields(cfg *ramendrv1alpha1.RamenConfig) drClusterOperatorFields {
	dco := cfg.DrClusterOperator

	return drClusterOperatorFields{
		channel:          dco.ChannelName,
		pkg:              dco.PackageName,
		namespace:        dco.NamespaceName,
		catalog:          dco.CatalogSourceName,
		catalogNamespace: dco.CatalogSourceNamespaceName,
		csv:              dco.ClusterServiceVersionName,
	}
}

// configMapFakeClient seeds the ConfigMap and the hub Subscription the case
// asks for, and fails List when it expects a lookup error.
func configMapFakeClient(t *testing.T, namespace string, tt configMapSubscriptionCase) client.Client {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	if err := operatorsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	objects := []client.Object{}

	if tt.existing != nil {
		configMapName := HubOperatorConfigMapName
		if tt.controllerType == ramendrv1alpha1.DRClusterType {
			configMapName = DrClusterOperatorConfigMapName
		}

		configMap, err := ConfigMapNew(namespace, configMapName, tt.existing)
		if err != nil {
			t.Fatal(err)
		}

		objects = append(objects, configMap)
	}

	if tt.withSubscription {
		objects = append(objects, &operatorsv1alpha1.Subscription{
			ObjectMeta: metav1.ObjectMeta{Name: "ramen-hub-operator", Namespace: namespace},
			Spec: &operatorsv1alpha1.SubscriptionSpec{
				Package:                "ramen-hub-operator",
				Channel:                "alpha",
				CatalogSource:          "ramen-catalog",
				CatalogSourceNamespace: "olm",
				StartingCSV:            "ramen-hub-operator.v0.1.0",
			},
		})
	}

	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...)
	if tt.listErr != nil {
		builder = builder.WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return tt.listErr
			},
		})
	}

	return builder.Build()
}
