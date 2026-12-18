/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"

	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"

	"github.com/openmcp-project/controller-utils/pkg/clusters"
	ctrlutils "github.com/openmcp-project/controller-utils/pkg/controller"
	"github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider"
	clusteraccess "github.com/openmcp-project/opencontrolplane-runtime/pkg/serviceprovider/clusteraccess"
	openmcpconsts "github.com/openmcp-project/openmcp-operator/api/constants"
	libutils "github.com/openmcp-project/openmcp-operator/lib/utils"

	apiv1alpha1 "github.com/openmcp-project/service-provider-argocd/api/v1alpha1"
	"github.com/openmcp-project/service-provider-argocd/internal/argocd"
)

// Condition reasons surfaced on the ArgoCD resource status.
const (
	reasonReconciling               = "Reconciling"
	reasonStalled                   = "Stalled"
	reasonInvalidVersion            = "InvalidVersion"
	reasonInvalidExposure           = "InvalidExposure"
	reasonEndpointPending           = "EndpointPending"
	reasonInstallFailed             = "InstallFailed"
	reasonUninstalling              = "Uninstalling"
	reasonProvisionerCreationFailed = "ProvisionerCreationFailed"
	reasonReadinessCheckFailed      = "ReadinessCheckFailed"
	reasonFailedToListApplications  = "FailedToListApplications"
	reasonTerminating               = "Terminating"

	// requeueInterval is how long to wait before re-checking asynchronous
	// progress (e.g. namespace teardown or blocked deletion). It is also how long
	// to wait before checking the managed resources again while Flux is still
	// working on them; their status changes don't trigger a reconcile.
	requeueInterval = 10 * time.Second
	// failedCheckInterval replaces requeueInterval once the not-ready managed resource has failed on its
	// current generation without stalling (Ready=False), e.g. a missing chart tag or a pull-secret error. Flux
	// keeps retrying those with backoff but can't fix them by itself, so polling every 10s only adds load.
	// 30s mirrors helm-controller's --requeue-dependency.
	failedCheckInterval = 30 * time.Second
)

// ArgoCDReconciler reconciles an ArgoCD object by provisioning ArgoCD onto the
// requesting Managed Control Plane.
type ArgoCDReconciler struct {
	// OnboardingCluster is the cluster where this controller watches ArgoCD resources and reacts to their changes.
	OnboardingCluster *clusters.Cluster
	// PlatformCluster is the cluster where this controller is deployed and configured.
	PlatformCluster *clusters.Cluster
	// PodNamespace is the namespace where this controller is deployed in.
	PodNamespace string
}

// CreateOrUpdate provisions (or converges) ArgoCD for the given resource. It is
// invoked on every add or update event.
func (r *ArgoCDReconciler) CreateOrUpdate(ctx context.Context, obj *apiv1alpha1.ArgoCD, pc *apiv1alpha1.ProviderConfig, clusterCtx clusteraccess.ClusterContext) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	skip, err := r.handleOperationAnnotation(ctx, obj)
	if err != nil {
		return ctrl.Result{}, err
	}
	if skip {
		return ctrl.Result{}, nil
	}

	serviceprovider.StatusProgressing(obj, reasonReconciling, "Reconcile is in progress")

	version, ok := pc.SelectVersion(obj.Spec.Version)
	if !ok {
		// Invalid user input: report it but do not requeue with an error, since
		// retrying without a spec change would be futile.
		msg := fmt.Sprintf("requested version %q is not offered by the provider configuration", obj.Spec.Version)
		log.Error(fmt.Errorf("rejecting ArgoCD request"), "invalid version requested", "reason", msg)
		argocd.StatusFailed(obj, reasonInvalidVersion, msg)
		return ctrl.Result{}, nil
	}

	if err := validateExposure(obj, clusterCtx.MCPCluster.APIServerEndpoint()); err != nil {
		// User error: report and stop, do not requeue with an error.
		log.Info("rejecting ArgoCD request", "reason", err.Error())
		argocd.StatusFailed(obj, reasonInvalidExposure, err.Error())
		return ctrl.Result{}, nil
	}

	warnIfExposureWithoutReloader(ctx, obj, pc)

	provisioner, err := r.provisionerFor(ctx, obj, pc, clusterCtx)
	if err != nil {
		log.Error(err, "failed to create provisioner")
		argocd.StatusFailed(obj, reasonProvisionerCreationFailed, err.Error())
		return ctrl.Result{}, err
	}

	if err := provisioner.Install(ctx, version); err != nil {
		log.Error(err, "failed to declare ArgoCD installation")
		argocd.StatusFailed(obj, reasonInstallFailed, err.Error())
		return ctrl.Result{}, err
	}

	readiness, message, working, err := provisioner.Ready(ctx)
	if err != nil {
		log.Error(err, "failed to check readiness")
		argocd.StatusFailed(obj, reasonReadinessCheckFailed, err.Error())
		return ctrl.Result{}, err
	}
	if result, waiting := waitForInstall(obj, readiness, message, working); waiting {
		return result, nil
	}

	// Exposure is optional. Without it there is no external endpoint to wait
	// for, so the resource is Ready as soon as ArgoCD is installed.
	if obj.Spec.Exposure == nil {
		obj.Status.Endpoint = ""
		serviceprovider.StatusReady(obj)
		return ctrl.Result{}, nil
	}

	// Exposure was requested: publish the endpoint and mark Ready only once it
	// is actually reachable.
	return r.reconcileEndpoint(ctx, provisioner, obj)
}

// waitForInstall sets the status of the ArgoCD object while its OCIRepository or HelmRelease isn't ready and reports
// whether CreateOrUpdate has to stop here, with the result to return. working reports whether Flux is still busy with a
// Pending resource, as opposed to it having failed on its current generation.
func waitForInstall(obj *apiv1alpha1.ArgoCD, readiness argocd.Readiness, message string, working bool) (ctrl.Result, bool) {
	switch readiness {
	case argocd.ReadinessStalled:
		// Flux has stopped retrying, so polling won't change anything. A spec change of the ArgoCD
		// object triggers a reconcile; otherwise the runtime's default requeue checks again.
		serviceprovider.StatusProgressing(obj, reasonStalled, message)
		return ctrl.Result{}, true
	case argocd.ReadinessPending:
		serviceprovider.StatusProgressing(obj, reasonReconciling, message)
		// Poll quickly only while Flux is busy with the current generation. A resource that failed
		// without stalling waits for a fix or for Flux's next retry, so back off.
		if working {
			return ctrl.Result{RequeueAfter: requeueInterval}, true
		}
		return ctrl.Result{RequeueAfter: failedCheckInterval}, true
	default:
		return ctrl.Result{}, false
	}
}

// reconcileEndpoint resolves the requested external endpoint. Once the
// LoadBalancer address and managed TLS certificate are in place it publishes the
// endpoint on the status and marks the resource Ready; until then it reports
// progress and requeues. It is only called when exposure is requested.
func (r *ArgoCDReconciler) reconcileEndpoint(ctx context.Context, provisioner *argocd.Provisioner, obj *apiv1alpha1.ArgoCD) (ctrl.Result, error) {
	endpoint, ready, err := provisioner.Endpoint(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !ready {
		// Do not publish the endpoint until it is actually reachable, per the
		// status.endpoint contract.
		obj.Status.Endpoint = ""
		serviceprovider.StatusProgressing(obj, reasonEndpointPending, "waiting for LoadBalancer address and managed TLS certificate")
		return ctrl.Result{RequeueAfter: requeueInterval}, nil
	}

	obj.Status.Endpoint = endpoint
	serviceprovider.StatusReady(obj)
	return ctrl.Result{}, nil
}

// Delete tears down ArgoCD for the given resource. It is invoked on every
// delete event and blocks while user-owned Applications still exist to avoid
// orphaning workloads.
func (r *ArgoCDReconciler) Delete(ctx context.Context, obj *apiv1alpha1.ArgoCD, pc *apiv1alpha1.ProviderConfig, clusterCtx clusteraccess.ClusterContext) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	serviceprovider.StatusTerminatingWithReason(obj, reasonTerminating, "Resource termination initiated; cleanup tasks are in progress")

	provisioner, err := r.provisionerFor(ctx, obj, pc, clusterCtx)
	if err != nil {
		log.Error(err, "failed to create provisioner")
		argocd.StatusFailed(obj, reasonProvisionerCreationFailed, err.Error())
		return ctrl.Result{}, err
	}

	// Guard: refuse to delete while the user still has Applications.
	appsCount, err := provisioner.CountUserArgoCDResources(ctx)
	if err != nil {
		log.Error(err, "failed to list ArgoCD resources")
		argocd.StatusFailed(obj, reasonFailedToListApplications, err.Error())
		return ctrl.Result{}, err
	}

	// Guard: refuse to delete while the user still has ArgoCD resources.
	if appsCount > 0 {
		serviceprovider.StatusTerminatingWithReason(obj, reasonTerminating, "deletion blocked: ArgoCD CR(s) still present")
		return ctrl.Result{RequeueAfter: requeueInterval}, nil
	}

	if err := provisioner.Uninstall(ctx); err != nil {
		log.Error(err, "failed to uninstall ArgoCD")
		argocd.StatusFailed(obj, reasonUninstalling, err.Error())
		return ctrl.Result{}, err
	}

	uninstalled, err := provisioner.IsUninstalled(ctx)
	if err != nil {
		log.Error(err, "failed to check uninstallation status")
		argocd.StatusFailed(obj, reasonUninstalling, err.Error())
		return ctrl.Result{}, err
	}
	if !uninstalled {
		return ctrl.Result{RequeueAfter: requeueInterval}, nil
	}

	// All Flux resources are gone — safe to remove the CA bundle secret now
	// that nothing holds a certSecretRef to it anymore.
	if err := provisioner.RemoveCABundle(ctx); err != nil {
		log.Error(err, "failed to remove CA bundle secret after uninstall")
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// provisionerFor resolves client values from the ArgoCD CR and builds a
// Provisioner for the given reconcile request.
func (r *ArgoCDReconciler) provisionerFor(ctx context.Context, obj *apiv1alpha1.ArgoCD, pc *apiv1alpha1.ProviderConfig, clusterCtx clusteraccess.ClusterContext) (*argocd.Provisioner, error) {
	clientValues, err := argocd.ResolveClientValues(ctx, r.OnboardingCluster.Client(), obj)
	if err != nil {
		return nil, fmt.Errorf("resolving client values: %w", err)
	}

	return r.newProvisioner(obj, pc, clusterCtx, clientValues, providerNamespace(clientValues))
}

// newProvisioner builds a Provisioner for the given reconcile request. The Flux
// resources live in the MCP's tenant namespace on the platform cluster, next to
// the MCP kubeconfig secret that the HelmRelease references.
func (r *ArgoCDReconciler) newProvisioner(obj *apiv1alpha1.ArgoCD, pc *apiv1alpha1.ProviderConfig, clusterCtx clusteraccess.ClusterContext, clientValues map[string]any, mcpNamespace string) (*argocd.Provisioner, error) {
	tenantNamespace := clusterCtx.MCPAccessSecretKey.Namespace
	if tenantNamespace == "" {
		// Fall back to a stable, deterministic namespace derived from the request.
		ns, err := libutils.StableMCPNamespace(obj.Name, obj.Namespace)
		if err != nil {
			return nil, fmt.Errorf("determining tenant namespace: %w", err)
		}
		tenantNamespace = ns
	}

	vaultRegistry, vaultTag := pc.VaultPluginImage()

	return argocd.NewProvisioner(argocd.ProvisionerConfig{
		PlatformClient:          r.PlatformCluster.Client(),
		MCPClient:               clusterCtx.MCPCluster.Client(),
		TenantNamespace:         tenantNamespace,
		MCPNamespace:            mcpNamespace,
		KubeConfigSecretName:    clusterCtx.MCPAccessSecretKey.Name,
		PodNamespace:            r.PodNamespace,
		PollInterval:            pc.PollInterval(),
		Exposure:                resolveExposure(obj, pc, clusterCtx.MCPCluster.APIServerEndpoint()),
		ClientValues:            clientValues,
		Reloader:                resolveReloader(pc),
		CABundleSecret:          pc.CABundleSecret(),
		CABundleSourceNamespace: r.PodNamespace,
		VaultPluginEnabled:      resolveVaultPlugin(obj, pc),
		VaultPluginRegistry:     vaultRegistry,
		VaultPluginTag:          vaultTag,
		VaultPluginOpenSource:   pc.OpenSource(),
	}), nil
}

// IsReferencedSecret implements serviceprovider.SecretWatcher. It reports
// whether the given Secret (observed in PodNamespace on the platform cluster)
// is referenced by any configured ArgoCD version's
// values.global.imagePullSecrets or chartPullSecret, or by the Reloader
// addon's chartPullSecret, so that changes to it (e.g. credential rotation)
// trigger reconciliation of all ArgoCD resources.
func (r *ArgoCDReconciler) IsReferencedSecret(ctx context.Context, secret *corev1.Secret, pc *apiv1alpha1.ProviderConfig) bool {
	if secret == nil || secret.Namespace != r.PodNamespace || pc == nil {
		return false
	}
	log := logf.FromContext(ctx)
	for _, version := range pc.Spec.Versions {
		if versionReferencesSecret(log, version, secret.Name) {
			return true
		}
	}
	return pc.Spec.Reloader != nil && pc.Spec.Reloader.ChartPullSecret == secret.Name
}

// versionReferencesSecret reports whether the given ArgoCD version references
// secretName, either as its chartPullSecret or anywhere in
// values.global.imagePullSecrets.
func versionReferencesSecret(log logr.Logger, version apiv1alpha1.ArgoCDVersion, secretName string) bool {
	if version.ChartPullSecret == secretName {
		return true
	}
	names, err := argocd.ImagePullSecretNames(version.Values)
	if err != nil {
		log.Error(err, "failed to extract image pull secret names from provider config version", "version", version.Version)
		return false
	}
	for _, name := range names {
		if name == secretName {
			return true
		}
	}
	return false
}

// providerNamespace resolves the target MCP namespace from the resolved client
// values. It reads the ArgoCD chart's namespaceOverride value if set, returning
// an empty string otherwise (NewProvisioner defaults that to DefaultNamespace).
func providerNamespace(clientValues map[string]any) string {
	ns, _ := clientValues["namespaceOverride"].(string)
	return ns
}

// hostPattern validates the tenant-supplied exposure host. It accepts a single
// DNS label (for example "argocd") or a dotted, fully-qualified domain name.
// Each label is 1-63 characters, starts and ends with an alphanumeric, and may
// contain hyphens in between. Matching is case-insensitive.
var hostPattern = regexp.MustCompile(`^(?i)[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*$`)

// validateExposure rejects requests whose exposure host is missing, malformed,
// or cannot be completed into a fully-qualified name. It returns nil when
// exposure is not requested. Because this runs before any provisioning, an
// invalid host results in no resources being created on the MCP.
func validateExposure(obj *apiv1alpha1.ArgoCD, mcpAPIServerHost string) error {
	e := obj.Spec.Exposure
	if e == nil {
		return nil
	}
	if e.Host == "" {
		return fmt.Errorf("spec.exposure.host is required when spec.exposure is set")
	}
	if !hostPattern.MatchString(e.Host) {
		return fmt.Errorf("spec.exposure.host %q is not a valid DNS name: each label must be 1-63 characters, start and end with an alphanumeric, and contain only letters, digits or hyphens", e.Host)
	}

	for _, cidr := range e.AllowedIPs {
		if _, _, err := net.ParseCIDR(strings.TrimSpace(cidr)); err != nil {
			return fmt.Errorf("spec.exposure.allowedIPs entry %q is not a valid CIDR range (for example 203.0.113.0/24 or 203.0.113.5/32): %w", cidr, err)
		}
	}

	fqdn, err := composeHost(e.Host, mcpAPIServerHost)
	if err != nil {
		return err
	}
	if len(fqdn) > 253 {
		return fmt.Errorf("resolved exposure host %q exceeds the maximum DNS name length of 253 characters", fqdn)
	}
	return nil
}

// deriveRootDomain extracts the shoot's root DNS zone from its apiserver URL by
// stripping the leading "api." label.
func deriveRootDomain(serverURL string) (string, error) {
	serverURL = strings.TrimSpace(serverURL)
	if serverURL == "" {
		return "", fmt.Errorf("empty apiserver URL")
	}
	u, err := url.Parse(serverURL)
	if err != nil {
		return "", fmt.Errorf("parsing apiserver URL %q: %w", serverURL, err)
	}
	host := u.Hostname()
	if host == "" {
		host = serverURL
	}
	labels := strings.Split(host, ".")
	if len(labels) < 3 || labels[0] != "api" {
		return "", fmt.Errorf("apiserver host %q is not shaped like \"api.<domain>\"; cannot derive base domain", host)
	}
	return strings.Join(labels[1:], "."), nil
}

// composeHost turns the tenant-provided host into a fully-qualified domain name.
func composeHost(host, mcpAPIServerHost string) (string, error) {
	host = strings.TrimSuffix(strings.TrimSpace(host), ".")
	if strings.Contains(host, ".") {
		return host, nil
	}
	baseDomain, err := deriveRootDomain(mcpAPIServerHost)
	if err != nil {
		return "", fmt.Errorf("spec.exposure.host %q is a bare label but the base domain could not be derived from the MCP apiserver host: %w", host, err)
	}
	return host + "." + baseDomain, nil
}

// resolveExposure combines the tenant's exposure request with the platform's
// exposure policy. It returns a disabled value when exposure is not requested.
func resolveExposure(obj *apiv1alpha1.ArgoCD, pc *apiv1alpha1.ProviderConfig, mcpAPIServerHost string) argocd.ExposureValues {
	e := obj.Spec.Exposure
	if e == nil {
		return argocd.ExposureValues{}
	}
	policy := pc.ExposurePolicy()
	_, reloaderEnabled := pc.ReloaderConfig()
	host, err := composeHost(e.Host, mcpAPIServerHost)
	if err != nil {
		host = e.Host
	}
	return argocd.ExposureValues{
		Enabled:         true,
		Host:            host,
		AllowedIPs:      e.AllowedIPs,
		DNSClass:        policy.DNSClass,
		DNSTTL:          policy.DNSTTL,
		CertPurpose:     policy.CertPurpose,
		ReloaderEnabled: reloaderEnabled,
	}
}

// resolveReloader returns the Reloader configuration from the ProviderConfig,
// or nil when Reloader is not enabled.
func resolveReloader(pc *apiv1alpha1.ProviderConfig) *apiv1alpha1.ReloaderConfig {
	cfg, ok := pc.ReloaderConfig()
	if !ok {
		return nil
	}
	return &cfg
}

// resolveVaultPlugin returns true when the ArgoCD Vault Plugin should be
// enabled for this instance. The ProviderConfig acts as a gate: if VaultPlugin
// is not enabled at the platform level it is always disabled regardless of what
// the ArgoCD CR requests. When the platform allows it, the ArgoCD CR's
// spec.vaultPlugin.enabled decides; if the CR omits the field it defaults to
// false.
func resolveVaultPlugin(obj *apiv1alpha1.ArgoCD, pc *apiv1alpha1.ProviderConfig) bool {
	if !pc.VaultPluginEnabled() {
		return false
	}
	if obj.Spec.VaultPlugin == nil {
		return false
	}
	return obj.Spec.VaultPlugin.Enabled
}

// warnIfExposureWithoutReloader logs when a tenant requests exposure but the
// platform has not enabled Reloader. Exposure still works, but argocd-server
// will not auto-restart when its managed TLS certificate rotates.
func warnIfExposureWithoutReloader(ctx context.Context, obj *apiv1alpha1.ArgoCD, pc *apiv1alpha1.ProviderConfig) {
	if obj.Spec.Exposure == nil {
		return
	}
	if _, ok := pc.ReloaderConfig(); ok {
		return
	}
	logf.FromContext(ctx).Info("exposure requested but Reloader is not enabled in the ProviderConfig; "+
		"argocd-server will not auto-restart when its managed TLS certificate rotates",
		"host", obj.Spec.Exposure.Host)
}

// handleOperationAnnotation honours the OpenControlPlane operation annotation on
// the ArgoCD resource. It returns skip=true when the resource is marked "ignore"
// (reconciliation should be a no-op), and clears the annotation when a one-shot
// "reconcile" is requested before proceeding. It is intentionally consulted only
// on the create/update path: an "ignore" must never block deletion/teardown.
func (r *ArgoCDReconciler) handleOperationAnnotation(ctx context.Context, obj *apiv1alpha1.ArgoCD) (bool, error) {
	log := logf.FromContext(ctx)

	value, ok := ctrlutils.GetAnnotation(obj, openmcpconsts.OperationAnnotation)
	if !ok {
		return false, nil
	}

	switch value {
	case openmcpconsts.OperationAnnotationValueIgnore:
		log.Info("Ignoring resource due to ignore operation annotation")
		return true, nil
	case openmcpconsts.OperationAnnotationValueReconcile:
		log.Info("Reconciliation requested via operation annotation. Removing annotation and proceeding with reconciliation")
		if err := ctrlutils.EnsureAnnotation(ctx, r.OnboardingCluster.Client(), obj, openmcpconsts.OperationAnnotation, openmcpconsts.OperationAnnotationValueReconcile, true, ctrlutils.DELETE); err != nil {
			return false, fmt.Errorf("failed to remove reconcile operation annotation: %w", err)
		}
	}

	return false, nil
}
