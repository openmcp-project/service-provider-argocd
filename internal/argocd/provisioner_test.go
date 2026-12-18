package argocd

import (
	"context"
	"strings"
	"testing"

	helmv2 "github.com/fluxcd/helm-controller/api/v2"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	apiv1alpha1 "github.com/openmcp-project/service-provider-argocd/api/v1alpha1"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatalf("adding client-go scheme: %v", err)
	}
	return scheme
}

func newSecret(name, namespace string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       data,
	}
}

func TestProvisionerReconcileImagePullSecrets_CopiesAndPrunes(t *testing.T) {
	scheme := newTestScheme(t)
	ctx := context.Background()

	podNamespace := "sp-argocd"
	mcpNamespace := "argocd"

	sourceSecret := newSecret("regcred", podNamespace, map[string][]byte{".dockerconfigjson": []byte(`{"auths":{}}`)})
	// Pre-existing orphaned secret on the MCP that should be pruned away.
	orphan := newSecret("stale", mcpNamespace, nil)
	orphan.Labels = map[string]string{managedByLabel: imagePullSecretManagedByValue}
	// A secret on the MCP that is not managed by us and must be left alone.
	unmanaged := newSecret("unmanaged", mcpNamespace, nil)

	platformClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(sourceSecret).Build()
	mcpClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(orphan, unmanaged).Build()

	p := &Provisioner{
		platformClient: platformClient,
		mcpClient:      mcpClient,
		mcpNamespace:   mcpNamespace,
		podNamespace:   podNamespace,
	}

	values := &apiextensionsv1.JSON{Raw: []byte(`{"global":{"imagePullSecrets":[{"name":"regcred"}]}}`)}
	if err := p.reconcileImagePullSecrets(ctx, values); err != nil {
		t.Fatalf("reconcileImagePullSecrets() error = %v", err)
	}

	// The referenced secret must now exist on the MCP, labeled as managed.
	copied := &corev1.Secret{}
	if err := mcpClient.Get(ctx, client.ObjectKey{Name: "regcred", Namespace: mcpNamespace}, copied); err != nil {
		t.Fatalf("expected secret to be copied to MCP: %v", err)
	}
	if copied.Labels[managedByLabel] != imagePullSecretManagedByValue {
		t.Fatalf("expected copied secret to carry managed-by label, got %v", copied.Labels)
	}
	if string(copied.Data[".dockerconfigjson"]) != `{"auths":{}}` {
		t.Fatalf("expected copied secret data to match source, got %v", copied.Data)
	}

	// The orphaned, previously-managed secret must be pruned.
	if err := mcpClient.Get(ctx, client.ObjectKey{Name: "stale", Namespace: mcpNamespace}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected orphaned managed secret to be deleted, got err=%v", err)
	}

	// The unmanaged secret must be untouched.
	if err := mcpClient.Get(ctx, client.ObjectKey{Name: "unmanaged", Namespace: mcpNamespace}, &corev1.Secret{}); err != nil {
		t.Fatalf("expected unmanaged secret to remain, got err=%v", err)
	}
}

func TestProvisionerReconcileImagePullSecrets_MissingSourceSecretErrors(t *testing.T) {
	scheme := newTestScheme(t)
	ctx := context.Background()

	platformClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	mcpClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	p := &Provisioner{
		platformClient: platformClient,
		mcpClient:      mcpClient,
		mcpNamespace:   "argocd",
		podNamespace:   "sp-argocd",
	}

	values := &apiextensionsv1.JSON{Raw: []byte(`{"global":{"imagePullSecrets":[{"name":"missing"}]}}`)}
	if err := p.reconcileImagePullSecrets(ctx, values); err == nil {
		t.Fatal("expected error when source secret is missing, got nil")
	}
}

func TestProvisionerRemoveImagePullSecrets_DeletesAllManaged(t *testing.T) {
	scheme := newTestScheme(t)
	ctx := context.Background()
	mcpNamespace := "argocd"

	managed1 := newSecret("regcred", mcpNamespace, nil)
	managed1.Labels = map[string]string{managedByLabel: imagePullSecretManagedByValue}
	managed2 := newSecret("other-cred", mcpNamespace, nil)
	managed2.Labels = map[string]string{managedByLabel: imagePullSecretManagedByValue}
	unmanaged := newSecret("unmanaged", mcpNamespace, nil)

	mcpClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(managed1, managed2, unmanaged).Build()

	p := &Provisioner{
		mcpClient:    mcpClient,
		mcpNamespace: mcpNamespace,
	}

	if err := p.removeImagePullSecrets(ctx); err != nil {
		t.Fatalf("removeImagePullSecrets() error = %v", err)
	}

	for _, name := range []string{"regcred", "other-cred"} {
		if err := mcpClient.Get(ctx, client.ObjectKey{Name: name, Namespace: mcpNamespace}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
			t.Fatalf("expected managed secret %q to be deleted, got err=%v", name, err)
		}
	}
	if err := mcpClient.Get(ctx, client.ObjectKey{Name: "unmanaged", Namespace: mcpNamespace}, &corev1.Secret{}); err != nil {
		t.Fatalf("expected unmanaged secret to remain, got err=%v", err)
	}
}

// ── chart pull secrets (replicated to tenantNamespace, platform cluster) ──────

func TestProvisionerReconcileChartPullSecrets_CopiesFromArgoCDVersionAndReloader(t *testing.T) {
	scheme := newTestScheme(t)
	ctx := context.Background()

	podNamespace := "sp-argocd"
	tenantNamespace := "tenant-ns"

	argoCredSource := newSecret("argo-regcred", podNamespace, map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"argo":{}}}`)})
	reloaderCredSource := newSecret("reloader-regcred", podNamespace, map[string][]byte{".dockerconfigjson": []byte(`{"auths":{"reloader":{}}}`)})

	platformClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(argoCredSource, reloaderCredSource).Build()

	p := &Provisioner{
		platformClient:  platformClient,
		tenantNamespace: tenantNamespace,
		podNamespace:    podNamespace,
		reloader:        &apiv1alpha1.ReloaderConfig{ChartPullSecret: "reloader-regcred"},
	}

	version := apiv1alpha1.ArgoCDVersion{ChartPullSecret: "argo-regcred"}
	if err := p.reconcileChartPullSecrets(ctx, version); err != nil {
		t.Fatalf("reconcileChartPullSecrets() error = %v", err)
	}

	for _, tc := range []struct {
		name   string
		source string
	}{
		{name: "argo-regcred", source: `{"auths":{"argo":{}}}`},
		{name: "reloader-regcred", source: `{"auths":{"reloader":{}}}`},
	} {
		copied := &corev1.Secret{}
		if err := platformClient.Get(ctx, client.ObjectKey{Name: tc.name, Namespace: tenantNamespace}, copied); err != nil {
			t.Fatalf("expected secret %q to be copied to tenant namespace: %v", tc.name, err)
		}
		if copied.Labels[chartPullSecretLabel] != "true" {
			t.Fatalf("expected copied secret %q to carry chart-pull-secret label, got %v", tc.name, copied.Labels)
		}
		if copied.Labels[managedByLabel] != managedByArgoCDValue {
			t.Fatalf("expected copied secret %q to carry managed-by label, got %v", tc.name, copied.Labels)
		}
		if string(copied.Data[".dockerconfigjson"]) != tc.source {
			t.Fatalf("copied secret %q data = %v, want %v", tc.name, copied.Data, tc.source)
		}
	}
}

func TestProvisionerReconcileChartPullSecrets_PrunesOrphanedAndLeavesUnmanaged(t *testing.T) {
	scheme := newTestScheme(t)
	ctx := context.Background()

	podNamespace := "sp-argocd"
	tenantNamespace := "tenant-ns"

	source := newSecret("regcred", podNamespace, map[string][]byte{".dockerconfigjson": []byte(`{"auths":{}}`)})

	// Previously-replicated secret for a chart pull secret that is no longer referenced.
	orphan := newSecret("stale-regcred", tenantNamespace, nil)
	orphan.Labels = map[string]string{managedByLabel: managedByArgoCDValue, chartPullSecretLabel: "true"}
	// A same-named secret in the tenant namespace that we never replicated (no label) — must be left alone.
	unmanaged := newSecret("hand-created", tenantNamespace, nil)

	platformClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(source, orphan, unmanaged).Build()

	p := &Provisioner{
		platformClient:  platformClient,
		tenantNamespace: tenantNamespace,
		podNamespace:    podNamespace,
	}

	version := apiv1alpha1.ArgoCDVersion{ChartPullSecret: "regcred"}
	if err := p.reconcileChartPullSecrets(ctx, version); err != nil {
		t.Fatalf("reconcileChartPullSecrets() error = %v", err)
	}

	if err := platformClient.Get(ctx, client.ObjectKey{Name: "stale-regcred", Namespace: tenantNamespace}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected orphaned chart pull secret to be pruned, got err=%v", err)
	}
	if err := platformClient.Get(ctx, client.ObjectKey{Name: "hand-created", Namespace: tenantNamespace}, &corev1.Secret{}); err != nil {
		t.Fatalf("expected unmanaged secret to remain, got err=%v", err)
	}
	if err := platformClient.Get(ctx, client.ObjectKey{Name: "regcred", Namespace: tenantNamespace}, &corev1.Secret{}); err != nil {
		t.Fatalf("expected referenced secret to be copied, got err=%v", err)
	}
}

func TestProvisionerReconcileChartPullSecrets_MissingSourceSecretErrors(t *testing.T) {
	scheme := newTestScheme(t)
	ctx := context.Background()

	platformClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	p := &Provisioner{
		platformClient:  platformClient,
		tenantNamespace: "tenant-ns",
		podNamespace:    "sp-argocd",
	}

	version := apiv1alpha1.ArgoCDVersion{ChartPullSecret: "missing"}
	if err := p.reconcileChartPullSecrets(ctx, version); err == nil {
		t.Fatal("expected error when source chart pull secret is missing, got nil")
	}
}

func TestProvisionerRemoveChartPullSecrets_DeletesAllManaged(t *testing.T) {
	scheme := newTestScheme(t)
	ctx := context.Background()
	tenantNamespace := "tenant-ns"

	managed1 := newSecret("argo-regcred", tenantNamespace, nil)
	managed1.Labels = map[string]string{managedByLabel: managedByArgoCDValue, chartPullSecretLabel: "true"}
	managed2 := newSecret("reloader-regcred", tenantNamespace, nil)
	managed2.Labels = map[string]string{managedByLabel: managedByArgoCDValue, chartPullSecretLabel: "true"}
	unmanaged := newSecret("hand-created", tenantNamespace, nil)

	platformClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(managed1, managed2, unmanaged).Build()

	p := &Provisioner{
		platformClient:  platformClient,
		tenantNamespace: tenantNamespace,
	}

	if err := p.removeChartPullSecrets(ctx); err != nil {
		t.Fatalf("removeChartPullSecrets() error = %v", err)
	}

	for _, name := range []string{"argo-regcred", "reloader-regcred"} {
		if err := platformClient.Get(ctx, client.ObjectKey{Name: name, Namespace: tenantNamespace}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
			t.Fatalf("expected managed chart pull secret %q to be deleted, got err=%v", name, err)
		}
	}
	if err := platformClient.Get(ctx, client.ObjectKey{Name: "hand-created", Namespace: tenantNamespace}, &corev1.Secret{}); err != nil {
		t.Fatalf("expected unmanaged secret to remain, got err=%v", err)
	}
}

const (
	testProviderNS = "provider-ns"
	testTenantNS   = "tenant-ns"
	testCASecret   = "my-ca"
	testCACert     = "-----BEGIN CERTIFICATE-----\nMIItest\n-----END CERTIFICATE-----\n"
)

// newScheme builds a runtime.Scheme suitable for provisioner unit tests.
func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("add clientgoscheme: %v", err)
	}
	if err := sourcev1.AddToScheme(s); err != nil {
		t.Fatalf("add sourcev1: %v", err)
	}
	return s
}

// caSecret returns a Secret with the given name/namespace pre-loaded with a
// PEM CA cert under the standard "ca.crt" key.
func caSecret(name, namespace, cert string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{"ca.crt": []byte(cert)},
	}
}

// newProvisioner builds a minimal Provisioner backed by a fake client.
func newTestProvisioner(fakeClient client.Client, caBundleSecret string) *Provisioner {
	return NewProvisioner(ProvisionerConfig{
		PlatformClient:          fakeClient,
		TenantNamespace:         testTenantNS,
		CABundleSecret:          caBundleSecret,
		CABundleSourceNamespace: testProviderNS,
	})
}

// ── ensureCABundle ────────────────────────────────────────────────────────────

func TestEnsureCABundle_Noop(t *testing.T) {
	fc := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()
	p := newTestProvisioner(fc, "")

	if err := p.ensureCABundle(context.Background()); err != nil {
		t.Fatalf("expected no error for empty caBundleSecret, got: %v", err)
	}
	if p.caCert != "" {
		t.Fatalf("expected empty caCert, got %q", p.caCert)
	}
}

func TestEnsureCABundle_MissingSource(t *testing.T) {
	fc := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()
	p := newTestProvisioner(fc, testCASecret)

	err := p.ensureCABundle(context.Background())
	if err == nil {
		t.Fatal("expected error when source secret is missing")
	}
}

func TestEnsureCABundle_CopiesSecretToTenantNamespace(t *testing.T) {
	src := caSecret(testCASecret, testProviderNS, testCACert)
	fc := fake.NewClientBuilder().
		WithScheme(newScheme(t)).
		WithObjects(src).
		Build()
	p := newTestProvisioner(fc, testCASecret)

	if err := p.ensureCABundle(context.Background()); err != nil {
		t.Fatalf("ensureCABundle: %v", err)
	}

	// Secret must exist in the tenant namespace.
	dst := &corev1.Secret{}
	if err := fc.Get(context.Background(), client.ObjectKey{
		Name:      testCASecret,
		Namespace: testTenantNS,
	}, dst); err != nil {
		t.Fatalf("expected CA secret in tenant namespace, got: %v", err)
	}
	if string(dst.Data["ca.crt"]) != testCACert {
		t.Fatalf("ca.crt mismatch: got %q, want %q", string(dst.Data["ca.crt"]), testCACert)
	}
	// The synced copy carries the managed-by label.
	if dst.Labels[managedByLabel] != managedByArgoCDValue {
		t.Fatalf("expected managed-by label %q, got %q", managedByArgoCDValue, dst.Labels[managedByLabel])
	}
	// p.caCert is populated for Helm values injection.
	if p.caCert != testCACert {
		t.Fatalf("p.caCert = %q, want %q", p.caCert, testCACert)
	}
}

func TestEnsureCABundle_Idempotent(t *testing.T) {
	src := caSecret(testCASecret, testProviderNS, testCACert)
	fc := fake.NewClientBuilder().
		WithScheme(newScheme(t)).
		WithObjects(src).
		Build()
	p := newTestProvisioner(fc, testCASecret)

	for i := range 3 {
		if err := p.ensureCABundle(context.Background()); err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
	}
	if p.caCert != testCACert {
		t.Fatalf("p.caCert = %q after repeated calls", p.caCert)
	}
}

func TestEnsureCABundle_MissingCACrtKey(t *testing.T) {
	// Secret exists but has no "ca.crt" key — the provisioner should not error,
	// but caCert must be empty (no injection into ArgoCD values).
	src := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testCASecret, Namespace: testProviderNS},
		Data:       map[string][]byte{"other-key": []byte("data")},
	}
	fc := fake.NewClientBuilder().
		WithScheme(newScheme(t)).
		WithObjects(src).
		Build()
	p := newTestProvisioner(fc, testCASecret)

	if err := p.ensureCABundle(context.Background()); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.caCert != "" {
		t.Fatalf("expected empty caCert when ca.crt key is absent, got %q", p.caCert)
	}
}

// ── applyOCIRepository ────────────────────────────────────────────────────────

func TestApplyOCIRepository_SetsCertSecretRef(t *testing.T) {
	fc := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()
	p := newTestProvisioner(fc, testCASecret)

	chartURL := "oci://example.com/charts/argocd"
	version := apiv1alpha1.ArgoCDVersion{
		Version:      "v1.0.0",
		ChartVersion: "1.0.0",
		ChartURL:     &chartURL,
	}

	if err := p.applyOCIRepository(context.Background(), version); err != nil {
		t.Fatalf("applyOCIRepository: %v", err)
	}

	repo := &sourcev1.OCIRepository{}
	if err := fc.Get(context.Background(), client.ObjectKey{
		Name:      ociRepositoryName,
		Namespace: testTenantNS,
	}, repo); err != nil {
		t.Fatalf("get OCIRepository: %v", err)
	}
	if repo.Spec.CertSecretRef == nil {
		t.Fatal("expected CertSecretRef to be set, got nil")
	}
	if repo.Spec.CertSecretRef.Name != testCASecret {
		t.Fatalf("CertSecretRef.Name = %q, want %q", repo.Spec.CertSecretRef.Name, testCASecret)
	}
}

func TestApplyOCIRepository_NoCertSecretRefWhenNoCA(t *testing.T) {
	fc := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()
	p := newTestProvisioner(fc, "")

	chartURL := "oci://example.com/charts/argocd"
	version := apiv1alpha1.ArgoCDVersion{
		Version:      "v1.0.0",
		ChartVersion: "1.0.0",
		ChartURL:     &chartURL,
	}

	if err := p.applyOCIRepository(context.Background(), version); err != nil {
		t.Fatalf("applyOCIRepository: %v", err)
	}

	repo := &sourcev1.OCIRepository{}
	if err := fc.Get(context.Background(), client.ObjectKey{
		Name:      ociRepositoryName,
		Namespace: testTenantNS,
	}, repo); err != nil {
		t.Fatalf("get OCIRepository: %v", err)
	}
	if repo.Spec.CertSecretRef != nil {
		t.Fatalf("expected CertSecretRef to be nil when no CA configured, got %+v", repo.Spec.CertSecretRef)
	}
}

func TestApplyReloaderOCIRepository_SetsCertSecretRef(t *testing.T) {
	fc := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()

	reloaderChartURL := "oci://example.com/charts/reloader"
	p := NewProvisioner(ProvisionerConfig{
		PlatformClient:          fc,
		TenantNamespace:         testTenantNS,
		CABundleSecret:          testCASecret,
		CABundleSourceNamespace: testProviderNS,
		Reloader: &apiv1alpha1.ReloaderConfig{
			ChartURL:     reloaderChartURL,
			ChartVersion: "1.0.0",
		},
	})

	if err := p.applyReloaderOCIRepository(context.Background()); err != nil {
		t.Fatalf("applyReloaderOCIRepository: %v", err)
	}

	repo := &sourcev1.OCIRepository{}
	if err := fc.Get(context.Background(), client.ObjectKey{
		Name:      reloaderOCIRepositoryName,
		Namespace: testTenantNS,
	}, repo); err != nil {
		t.Fatalf("get Reloader OCIRepository: %v", err)
	}
	if repo.Spec.CertSecretRef == nil {
		t.Fatal("expected CertSecretRef to be set on Reloader OCIRepository, got nil")
	}
	if repo.Spec.CertSecretRef.Name != testCASecret {
		t.Fatalf("CertSecretRef.Name = %q, want %q", repo.Spec.CertSecretRef.Name, testCASecret)
	}
}

func TestApplyReloaderOCIRepository_NoCertSecretRefWhenNoCA(t *testing.T) {
	fc := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()

	reloaderChartURL := "oci://example.com/charts/reloader"
	p := NewProvisioner(ProvisionerConfig{
		PlatformClient:  fc,
		TenantNamespace: testTenantNS,
		Reloader: &apiv1alpha1.ReloaderConfig{
			ChartURL:     reloaderChartURL,
			ChartVersion: "1.0.0",
		},
	})

	if err := p.applyReloaderOCIRepository(context.Background()); err != nil {
		t.Fatalf("applyReloaderOCIRepository: %v", err)
	}

	repo := &sourcev1.OCIRepository{}
	if err := fc.Get(context.Background(), client.ObjectKey{
		Name:      reloaderOCIRepositoryName,
		Namespace: testTenantNS,
	}, repo); err != nil {
		t.Fatalf("get Reloader OCIRepository: %v", err)
	}
	if repo.Spec.CertSecretRef != nil {
		t.Fatalf("expected CertSecretRef to be nil when no CA configured, got %+v", repo.Spec.CertSecretRef)
	}
}

// ── RemoveCABundle ────────────────────────────────────────────────────────────

func TestRemoveCABundle_Noop(t *testing.T) {
	fc := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()
	p := newTestProvisioner(fc, "")

	if err := p.RemoveCABundle(context.Background()); err != nil {
		t.Fatalf("expected no error for empty caBundleSecret, got: %v", err)
	}
}

func TestRemoveCABundle_DeletesTenantCopy(t *testing.T) {
	// Pre-create the synced copy in the tenant namespace (simulating a previous Install).
	tenantCopy := caSecret(testCASecret, testTenantNS, testCACert)
	fc := fake.NewClientBuilder().
		WithScheme(newScheme(t)).
		WithObjects(tenantCopy).
		Build()
	p := newTestProvisioner(fc, testCASecret)

	if err := p.RemoveCABundle(context.Background()); err != nil {
		t.Fatalf("RemoveCABundle: %v", err)
	}

	// Secret must be gone from the tenant namespace.
	got := &corev1.Secret{}
	err := fc.Get(context.Background(), client.ObjectKey{
		Name:      testCASecret,
		Namespace: testTenantNS,
	}, got)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected NotFound after RemoveCABundle, got: %v", err)
	}
}

func TestRemoveCABundle_AlreadyGone(t *testing.T) {
	fc := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()
	p := newTestProvisioner(fc, testCASecret)

	// Secret was never created — should be a no-op, not an error.
	if err := p.RemoveCABundle(context.Background()); err != nil {
		t.Fatalf("expected no error when secret is already absent, got: %v", err)
	}
}

func TestRemoveCABundle_DoesNotDeleteSourceSecret(t *testing.T) {
	// The source secret in the provider namespace must never be touched.
	providerSecret := caSecret(testCASecret, testProviderNS, testCACert)
	tenantCopy := caSecret(testCASecret, testTenantNS, testCACert)
	fc := fake.NewClientBuilder().
		WithScheme(newScheme(t)).
		WithObjects(providerSecret, tenantCopy).
		Build()
	p := newTestProvisioner(fc, testCASecret)

	if err := p.RemoveCABundle(context.Background()); err != nil {
		t.Fatalf("RemoveCABundle: %v", err)
	}

	// Source secret in the provider namespace must still be there.
	got := &corev1.Secret{}
	if err := fc.Get(context.Background(), client.ObjectKey{
		Name:      testCASecret,
		Namespace: testProviderNS,
	}, got); err != nil {
		t.Fatalf("source secret in provider namespace was unexpectedly deleted: %v", err)
	}
}

// ── CountUserArgoCDResources (deletion guard) ──────────────────────────────────

// mcpSchemeWithArgoProj registers the ArgoCD Application, ApplicationSet, and
// AppProject list/item kinds as unstructured so a fake MCP client can serve
// List calls for the deletion guard.
func mcpSchemeWithArgoProj(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, listGVK := range []schema.GroupVersionKind{applicationListGVK, applicationSetListGVK, appProjectListGVK} {
		itemGVK := listGVK
		itemGVK.Kind = strings.TrimSuffix(listGVK.Kind, "List")
		s.AddKnownTypeWithName(itemGVK, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(listGVK, &unstructured.UnstructuredList{})
	}
	return s
}

// argoProject builds an unstructured ArgoCD AppProject with the given coordinates.
func argoProject(name, namespace string) *unstructured.Unstructured {
	gvk := appProjectListGVK
	gvk.Kind = "AppProject"
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	obj.SetName(name)
	obj.SetNamespace(namespace)
	return obj
}

// newGuardProvisioner builds a Provisioner whose MCP client is backed by the
// given objects, installed into DefaultNamespace.
func newGuardProvisioner(t *testing.T, objs ...client.Object) *Provisioner {
	t.Helper()
	fc := fake.NewClientBuilder().
		WithScheme(mcpSchemeWithArgoProj(t)).
		WithObjects(objs...).
		Build()
	return NewProvisioner(ProvisionerConfig{MCPClient: fc, MCPNamespace: DefaultNamespace})
}

func TestCountUserArgoCDResources_ExcludesDefaultAppProject(t *testing.T) {
	// Only ArgoCD's auto-created default project exists. It must not count, or the
	// deletion guard would stay tripped forever and the ArgoCD CR could never be
	// deleted — the exact teardown hang observed in the e2e CustomCA test.
	p := newGuardProvisioner(t, argoProject(defaultAppProjectName, DefaultNamespace))

	n, err := p.CountUserArgoCDResources(context.Background())
	if err != nil {
		t.Fatalf("CountUserArgoCDResources: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected 0 user resources (default AppProject excluded), got %d", n)
	}
}

func TestCountUserArgoCDResources_CountsUserAppProjects(t *testing.T) {
	// A user-created project alongside the default one must still block deletion.
	p := newGuardProvisioner(t,
		argoProject(defaultAppProjectName, DefaultNamespace),
		argoProject("team-a", DefaultNamespace),
	)

	n, err := p.CountUserArgoCDResources(context.Background())
	if err != nil {
		t.Fatalf("CountUserArgoCDResources: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 user AppProject, got %d", n)
	}
}

func TestCountUserArgoCDResources_CountsDefaultNamedProjectInOtherNamespace(t *testing.T) {
	// The exclusion is scoped to the install namespace: a project that merely
	// happens to be named "default" elsewhere is a real user resource.
	p := newGuardProvisioner(t, argoProject(defaultAppProjectName, "team-ns"))

	n, err := p.CountUserArgoCDResources(context.Background())
	if err != nil {
		t.Fatalf("CountUserArgoCDResources: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 user AppProject in another namespace, got %d", n)
	}
}

func TestCountUserArgoCDResources_NoResources(t *testing.T) {
	p := newGuardProvisioner(t)

	n, err := p.CountUserArgoCDResources(context.Background())
	if err != nil {
		t.Fatalf("CountUserArgoCDResources: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected 0 resources, got %d", n)
	}
}

func TestProvisionerReady(t *testing.T) {
	const (
		currentRevision = "9.1.0@sha256:current"
		currentDigest   = "sha256:current"
		previousDigest  = "sha256:previous"
	)
	readyConditions := []metav1.Condition{{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue}}
	stalledConditions := []metav1.Condition{
		{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, Message: "install failed"},
		{Type: fluxmeta.StalledCondition, Status: metav1.ConditionTrue, Message: "install retries exhausted"},
	}
	// The condition sets below are what Flux leaves on the objects. A failure without stalling keeps
	// Reconciling=True; only Ready tells busy (Unknown) from failed (False).
	hrInstallFailedConditions := []metav1.Condition{
		{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, Reason: helmv2.InstallFailedReason, Message: "install failed"},
		{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingWithRetryReason},
	}
	hrRESTClientErrorConditions := []metav1.Condition{
		{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "RESTClientError", Message: "failed to get kubeconfig"},
		{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingReason, Message: "Fulfilling prerequisites"},
	}
	hrBusyConditions := []metav1.Condition{
		{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionUnknown, Reason: fluxmeta.ProgressingReason, Message: "Running 'upgrade' action"},
		{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingReason},
	}
	ociFetchFailedConditions := []metav1.Condition{
		{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, Reason: sourcev1.ReadOperationFailedReason, Message: "tag not found"},
		{Type: sourcev1.FetchFailedCondition, Status: metav1.ConditionTrue, Reason: sourcev1.ReadOperationFailedReason},
		{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingWithRetryReason},
	}
	tests := []struct {
		name        string
		generation  int64
		conditions  []metav1.Condition
		hrDigest    string
		ociRevision string // empty: OCIRepository without an artifact
		noOCIRepo   bool
		ociGen      int64
		ociConds    []metav1.Condition // nil: Ready=True for generation 0
		want        Readiness
		wantMessage string
		wantWorking bool
	}{
		{
			name:        "no conditions",
			want:        ReadinessPending,
			wantMessage: "HelmRelease has not reported readiness yet",
			wantWorking: true,
		},
		{
			name:        "ready",
			conditions:  readyConditions,
			hrDigest:    currentDigest,
			ociRevision: currentRevision,
			want:        ReadinessReady,
		},
		{
			// helm-controller may have failed on the current chart before recording its digest.
			name:        "failure with the previous chart's digest is not working",
			conditions:  hrRESTClientErrorConditions,
			hrDigest:    previousDigest,
			ociRevision: currentRevision,
			want:        ReadinessPending,
			wantMessage: "failed to get kubeconfig",
			wantWorking: false,
		},
		{
			name:        "stalled carries stalled message",
			conditions:  stalledConditions,
			hrDigest:    currentDigest,
			ociRevision: currentRevision,
			want:        ReadinessStalled,
			wantMessage: "install retries exhausted",
		},
		{
			// helm-controller after an install failure with retries left: Reconciling stays True.
			name:        "helm release install failure keeps reconciling but is not working",
			conditions:  hrInstallFailedConditions,
			hrDigest:    currentDigest,
			ociRevision: currentRevision,
			want:        ReadinessPending,
			wantMessage: "install failed",
			wantWorking: false,
		},
		{
			// helm-controller's end state after a prerequisite failure: it marks Reconciling at the start of
			// the reconcile and doesn't remove it when it fails.
			name:        "helm release client error keeps reconciling but is not working",
			conditions:  hrRESTClientErrorConditions,
			hrDigest:    currentDigest,
			ociRevision: currentRevision,
			want:        ReadinessPending,
			wantMessage: "failed to get kubeconfig",
			wantWorking: false,
		},
		{
			name:        "helm release running an action is working",
			conditions:  hrBusyConditions,
			hrDigest:    currentDigest,
			ociRevision: currentRevision,
			want:        ReadinessPending,
			wantMessage: "Running 'upgrade' action",
			wantWorking: true,
		},
		{
			name:        "ready of an older generation",
			generation:  2,
			conditions:  []metav1.Condition{{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue, ObservedGeneration: 1}},
			want:        ReadinessPending,
			wantMessage: "Waiting for Flux to reconcile the latest HelmRelease changes",
			wantWorking: true,
		},
		{
			name:       "stalled of an older generation",
			generation: 2,
			conditions: []metav1.Condition{
				{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, ObservedGeneration: 1},
				{Type: fluxmeta.StalledCondition, Status: metav1.ConditionTrue, ObservedGeneration: 1},
			},
			want:        ReadinessPending,
			wantMessage: "Waiting for Flux to reconcile the latest HelmRelease changes",
			wantWorking: true,
		},
		{
			name:        "ready for the previous chart",
			conditions:  readyConditions,
			hrDigest:    previousDigest,
			ociRevision: currentRevision,
			want:        ReadinessPending,
			wantMessage: "Waiting for Flux to apply the current chart",
			wantWorking: true,
		},
		{
			name:        "stalled on the previous chart carries the Ready message",
			conditions:  stalledConditions,
			hrDigest:    previousDigest,
			ociRevision: currentRevision,
			want:        ReadinessPending,
			wantMessage: "Waiting for Flux to apply the current chart: install failed",
			wantWorking: true,
		},
		{
			name:        "stalled before any attempt",
			conditions:  stalledConditions,
			hrDigest:    "",
			ociRevision: currentRevision,
			want:        ReadinessStalled,
			wantMessage: "install retries exhausted",
		},
		{
			name:        "ready for a non-semver tag",
			conditions:  readyConditions,
			hrDigest:    "latest@" + currentDigest,
			ociRevision: "latest@" + currentDigest,
			want:        ReadinessReady,
		},
		{
			name:        "ready for the previous chart of a non-semver tag",
			conditions:  readyConditions,
			hrDigest:    "latest@" + previousDigest,
			ociRevision: "latest@" + currentDigest,
			want:        ReadinessPending,
			wantMessage: "Waiting for Flux to apply the current chart",
			wantWorking: true,
		},
		{
			name:        "stalled without an artifact keeps the verdict",
			conditions:  stalledConditions,
			want:        ReadinessStalled,
			wantMessage: "install retries exhausted",
		},
		{
			name:        "ready without an OCIRepository",
			conditions:  readyConditions,
			hrDigest:    currentDigest,
			noOCIRepo:   true,
			want:        ReadinessPending,
			wantMessage: "Waiting for the OCIRepository to be created",
			wantWorking: true,
		},
		{
			name:        "ready for the artifact of an OCIRepository of an older generation",
			conditions:  readyConditions,
			hrDigest:    previousDigest,
			ociRevision: "9.0.0@" + previousDigest,
			ociGen:      2,
			ociConds:    []metav1.Condition{{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue, ObservedGeneration: 1}},
			want:        ReadinessPending,
			wantMessage: "Waiting for Flux to reconcile the latest OCIRepository changes",
			wantWorking: true,
		},
		{
			name:        "OCIRepository without conditions",
			conditions:  readyConditions,
			ociConds:    []metav1.Condition{},
			want:        ReadinessPending,
			wantMessage: "OCIRepository has not reported readiness yet",
			wantWorking: true,
		},
		{
			// A typo'd chart version: source-controller can't fetch the tag and keeps Reconciling=True.
			name:        "OCIRepository fetch failure keeps reconciling but is not working",
			conditions:  readyConditions,
			hrDigest:    currentDigest,
			ociRevision: currentRevision,
			ociConds:    ociFetchFailedConditions,
			want:        ReadinessPending,
			wantMessage: "tag not found",
			wantWorking: false,
		},
		{
			name:        "OCIRepository running an action is working",
			conditions:  readyConditions,
			hrDigest:    currentDigest,
			ociRevision: currentRevision,
			ociConds: []metav1.Condition{
				{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionUnknown, Reason: fluxmeta.ProgressingReason, Message: "building artifact"},
				{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingReason},
			},
			want:        ReadinessPending,
			wantMessage: "building artifact",
			wantWorking: true,
		},
		{
			name:        "stalled OCIRepository",
			conditions:  readyConditions,
			hrDigest:    currentDigest,
			ociRevision: currentRevision,
			ociConds: []metav1.Condition{
				{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, Message: "invalid ref"},
				{Type: fluxmeta.StalledCondition, Status: metav1.ConditionTrue, Message: "invalid tag"},
			},
			want:        ReadinessStalled,
			wantMessage: "invalid tag",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheme := newScheme(t)
			if err := helmv2.AddToScheme(scheme); err != nil {
				t.Fatalf("add helmv2: %v", err)
			}
			objs := []client.Object{&helmv2.HelmRelease{
				ObjectMeta: metav1.ObjectMeta{Name: helmReleaseName, Namespace: testTenantNS, Generation: tc.generation},
				Status:     helmv2.HelmReleaseStatus{Conditions: tc.conditions, LastAttemptedRevisionDigest: tc.hrDigest},
			}}
			if !tc.noOCIRepo {
				repo := &sourcev1.OCIRepository{
					ObjectMeta: metav1.ObjectMeta{Name: ociRepositoryName, Namespace: testTenantNS, Generation: tc.ociGen},
					Status:     sourcev1.OCIRepositoryStatus{Conditions: tc.ociConds},
				}
				if tc.ociConds == nil {
					repo.Status.Conditions = readyConditions
				}
				if tc.ociRevision != "" {
					repo.Status.Artifact = &fluxmeta.Artifact{Revision: tc.ociRevision}
				}
				objs = append(objs, repo)
			}
			p := NewProvisioner(ProvisionerConfig{
				PlatformClient:  fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build(),
				TenantNamespace: testTenantNS,
			})

			got, message, working, err := p.Ready(context.Background())
			if err != nil {
				t.Fatalf("Ready: %v", err)
			}
			if got != tc.want {
				t.Errorf("readiness: got %q, want %q", got, tc.want)
			}
			if message != tc.wantMessage {
				t.Errorf("message: got %q, want %q", message, tc.wantMessage)
			}
			if working != tc.wantWorking {
				t.Errorf("working: got %v, want %v", working, tc.wantWorking)
			}
		})
	}
}

func TestArtifactDigest(t *testing.T) {
	for revision, want := range map[string]string{
		"9.1.0@sha256:abc": "sha256:abc",
		"sha256:abc":       "sha256:abc",
	} {
		if got := artifactDigest(revision); got != want {
			t.Errorf("artifactDigest(%q): got %q, want %q", revision, got, want)
		}
	}
}

func TestAttemptedArtifact(t *testing.T) {
	tests := []struct {
		lastAttempted, revision string
		want                    bool
	}{
		{"sha256:a", "9.1.0@sha256:a", true},
		{"latest@sha256:a", "latest@sha256:a", true},
		{"sha256:a", "sha256:a", true},
		{"sha256:b", "latest@sha256:a", false},
		{"sha256:b", "9.1.0@sha256:a", false},
	}
	for _, tc := range tests {
		if got := attemptedArtifact(tc.lastAttempted, tc.revision); got != tc.want {
			t.Errorf("attemptedArtifact(%q, %q): got %t, want %t", tc.lastAttempted, tc.revision, got, tc.want)
		}
	}
}
