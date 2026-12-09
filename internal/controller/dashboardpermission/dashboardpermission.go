/*
Copyright 2025 The Crossplane Authors.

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

package dashboardpermission

import (
	"context"
	"regexp"
	"sort"
	"strconv"
	"strings"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/controller"
	"github.com/crossplane/crossplane-runtime/v2/pkg/event"
	"github.com/crossplane/crossplane-runtime/v2/pkg/feature"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/ratelimiter"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reference"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/crossplane-runtime/v2/pkg/statemetrics"
	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/crossplane/provider-gf/apis/oss/v1alpha1"
	apisv1alpha1 "github.com/crossplane/provider-gf/apis/v1alpha1"
	"github.com/crossplane/provider-gf/internal/clients/grafana"
	"github.com/crossplane/provider-gf/internal/controller/common"
)

const (
	errNotDashboardPermission = "managed resource is not a DashboardPermission custom resource"
	errTrackPCUsage           = "cannot track ProviderConfig usage"
	errGetPC                  = "cannot get ProviderConfig"
	errNewClient              = "cannot create Grafana client" //nolint:unused
	errInvalidExternalName    = "invalid external name format, expected <orgId>:<dashboardUid>"
	errResolveOrgRef          = "cannot resolve organization reference"
	errMissingDashboard       = "dashboard reference is required: specify dashboardUid, dashboardRef, or dashboardSelector"
)

// formatExternalName creates an external name in the format <orgId>:<dashboardUid>.
func formatExternalName(orgID int64, dashboardUID string) string {
	return strconv.FormatInt(orgID, 10) + ":" + dashboardUID
}

// parseExternalName parses an external name in the format <orgId>:<dashboardUid>.
func parseExternalName(externalName string) (int64, string, error) { //nolint:unparam
	parts := strings.SplitN(externalName, ":", 2)
	if len(parts) != 2 || parts[1] == "" {
		return 0, "", errors.New(errInvalidExternalName)
	}
	orgID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, "", errors.Wrap(err, errInvalidExternalName)
	}
	return orgID, parts[1], nil
}

// dashboardAPIVersionPattern matches Grafana dashboard.grafana.app API versions,
// both pre-release (v0alpha1, v1beta1, v2alpha1, v2beta1, ...) and stable/GA
// versions (v1, v2, ...) now that the K8s-style dashboard API has graduated
// some versions out of alpha/beta. Kept in sync with the identical pattern in
// the dashboard controller package.
var dashboardAPIVersionPattern = regexp.MustCompile(`^v[0-9]+(?:(?:alpha|beta)[0-9]+)?$`)

// ExtractDashboardUID extracts the dashboard UID from a Dashboard resource's external name.
// Supports both V1 and V2 external name formats:
//   - V1: <orgId>:<uid> → returns <uid>
//   - V2: <orgId>:<apiVersion>:<name> → returns <name>
func ExtractDashboardUID() reference.ExtractValueFn {
	return func(mg resource.Managed) string {
		dash, ok := mg.(*v1alpha1.Dashboard)
		if !ok {
			return ""
		}
		externalName := meta.GetExternalName(dash)
		if externalName == "" {
			return ""
		}

		// Check if V2 format: <orgId>:<apiVersion>:<name>
		parts := strings.SplitN(externalName, ":", 3)
		if len(parts) == 3 && parts[1] != "" && parts[2] != "" {
			// Check if second part looks like a Grafana API version
			if dashboardAPIVersionPattern.MatchString(parts[1]) {
				// V2 format - return the name (third part)
				return parts[2]
			}
		}

		// V1 format: <orgId>:<uid>
		parts = strings.SplitN(externalName, ":", 2)
		if len(parts) != 2 {
			return ""
		}
		return parts[1]
	}
}

// Setup adds a controller that reconciles DashboardPermission managed resources.
func Setup(mgr ctrl.Manager, o controller.Options) error {
	name := managed.ControllerName(v1alpha1.DashboardPermissionGroupKind)

	opts := []managed.ReconcilerOption{
		managed.WithExternalConnector(&connector{
			kube:  mgr.GetClient(),
			usage: resource.NewProviderConfigUsageTracker(mgr.GetClient(), &apisv1alpha1.ProviderConfigUsage{}),
		}),
		managed.WithLogger(o.Logger.WithValues("controller", name)),
		managed.WithPollInterval(o.PollInterval),
		managed.WithRecorder(event.NewAPIRecorder(mgr.GetEventRecorderFor(name))),
	}

	if o.Features.Enabled(feature.EnableBetaManagementPolicies) {
		opts = append(opts, managed.WithManagementPolicies())
	}
	if o.Features.Enabled(feature.EnableAlphaChangeLogs) {
		opts = append(opts, managed.WithChangeLogger(o.ChangeLogOptions.ChangeLogger))
	}
	if o.MetricOptions != nil {
		opts = append(opts, managed.WithMetricRecorder(o.MetricOptions.MRMetrics))
	}
	if o.MetricOptions != nil && o.MetricOptions.MRStateMetrics != nil {
		stateMetricsRecorder := statemetrics.NewMRStateRecorder(
			mgr.GetClient(), o.Logger, o.MetricOptions.MRStateMetrics, &v1alpha1.DashboardPermissionList{}, o.MetricOptions.PollStateMetricInterval,
		)
		if err := mgr.Add(stateMetricsRecorder); err != nil {
			return errors.Wrap(err, "cannot register MR state metrics recorder")
		}
	}

	r := managed.NewReconciler(mgr, resource.ManagedKind(v1alpha1.DashboardPermissionGroupVersionKind), opts...)

	return ctrl.NewControllerManagedBy(mgr).
		Named(name).
		WithOptions(o.ForControllerRuntime()).
		WithEventFilter(resource.DesiredStateChanged()).
		For(&v1alpha1.DashboardPermission{}).
		Complete(ratelimiter.NewReconciler(name, r, o.GlobalRateLimiter))
}

// SetupGated adds a controller that reconciles DashboardPermission managed resources with safe-start support.
func SetupGated(mgr ctrl.Manager, o controller.Options) error {
	o.Gate.Register(func() {
		if err := Setup(mgr, o); err != nil {
			panic(errors.Wrap(err, "cannot setup DashboardPermission controller"))
		}
	}, v1alpha1.DashboardPermissionGroupVersionKind)
	return nil
}

type connector struct {
	kube  client.Client
	usage *resource.ProviderConfigUsageTracker
}

func (c *connector) Connect(ctx context.Context, mg resource.Managed) (managed.ExternalClient, error) { //nolint:gocyclo
	cr, ok := mg.(*v1alpha1.DashboardPermission)
	if !ok {
		return nil, errors.New(errNotDashboardPermission)
	}

	if err := c.usage.Track(ctx, cr); err != nil {
		return nil, errors.Wrap(err, errTrackPCUsage)
	}

	m := mg.(resource.ModernManaged)
	ref := m.GetProviderConfigReference()

	pc := &apisv1alpha1.ProviderConfig{}
	if err := c.kube.Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: m.GetNamespace()}, pc); err != nil {
		return nil, errors.Wrap(err, errGetPC)
	}
	pcSpec := pc.Spec

	cfg := grafana.Config{URL: pcSpec.URL, OrgID: pcSpec.OrgID}

	switch pcSpec.Credentials.AuthType {
	case apisv1alpha1.AuthTypeBasic:
		if pcSpec.Credentials.BasicAuth == nil {
			return nil, errors.New("basicAuth is required when authType is basic")
		}
		username, err := c.getSecretValue(ctx, m.GetNamespace(), pcSpec.Credentials.BasicAuth.UsernameSecretRef)
		if err != nil {
			return nil, errors.Wrap(err, "cannot get username from secret")
		}
		password, err := c.getSecretValue(ctx, m.GetNamespace(), pcSpec.Credentials.BasicAuth.PasswordSecretRef)
		if err != nil {
			return nil, errors.Wrap(err, "cannot get password from secret")
		}
		cfg.Username = username
		cfg.Password = password
	case apisv1alpha1.AuthTypeToken:
		if pcSpec.Credentials.TokenAuth == nil {
			return nil, errors.New("tokenAuth is required when authType is token")
		}
		token, err := c.getSecretValue(ctx, m.GetNamespace(), pcSpec.Credentials.TokenAuth.TokenSecretRef)
		if err != nil {
			return nil, errors.Wrap(err, "cannot get token from secret")
		}
		cfg.Token = token
	default:
		return nil, errors.Errorf("unsupported auth type: %s", pcSpec.Credentials.AuthType)
	}

	gfClient, err := grafana.NewClient(cfg)
	if err != nil {
		return nil, errors.Wrap(err, errNewClient)
	}

	// Pin already-created resources to their existing org so a Selector
	// matching multiple Organizations can't drift them to a newly created one.
	currentOrgID := ""
	if en := meta.GetExternalName(cr); en != "" {
		if oid, _, err := parseExternalName(en); err == nil {
			currentOrgID = strconv.FormatInt(oid, 10)
		}
	}

	// Resolve orgID from OrgRef/OrgSelector, direct OrgID, or ProviderConfig
	orgID, err := common.ResolveOrgID(ctx, c.kube, cr,
		cr.Spec.ForProvider.OrgRef,
		cr.Spec.ForProvider.OrgSelector,
		cr.Spec.ForProvider.OrgID,
		pcSpec.OrgID,
		currentOrgID)
	if err != nil {
		return nil, errors.Wrap(err, errResolveOrgRef)
	}
	gfClient.SetOrgID(orgID)

	// Don't fail Connect() if dashboard resolution fails - this allows Delete() to work
	// when the referenced dashboard doesn't exist. Create() and Update() will return
	// a clear error if dashboard is required but not resolved.
	dashboardUID := c.resolveDashboardUID(ctx, cr)

	return &external{client: gfClient, kube: c.kube, orgID: orgID, dashboardUID: dashboardUID}, nil
}

func (c *connector) getSecretValue(ctx context.Context, namespace string, ref xpv1.SecretKeySelector) (string, error) {
	secretRef := ref
	if secretRef.Namespace == "" {
		secretRef.Namespace = namespace
	}
	data, err := resource.CommonCredentialExtractor(ctx, xpv1.CredentialsSourceSecret, c.kube, xpv1.CommonCredentialSelectors{SecretRef: &secretRef})
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// extractUIDFromExternalName attempts to extract the UID from an external name.
func extractUIDFromExternalName(cr resource.Managed) string {
	externalName := meta.GetExternalName(cr)
	if externalName == "" {
		return ""
	}
	_, uid, err := parseExternalName(externalName)
	if err != nil {
		return ""
	}
	return uid
}

func (c *connector) resolveDashboardUID(ctx context.Context, cr *v1alpha1.DashboardPermission) string {
	// If direct UID is provided, use it
	if cr.Spec.ForProvider.DashboardUID != nil && *cr.Spec.ForProvider.DashboardUID != "" {
		return *cr.Spec.ForProvider.DashboardUID
	}

	// Try to resolve from reference
	if cr.Spec.ForProvider.DashboardRef != nil || cr.Spec.ForProvider.DashboardSelector != nil {
		rsp, err := reference.NewAPIResolver(c.kube, cr).Resolve(ctx, reference.ResolutionRequest{
			CurrentValue: "",
			Reference:    cr.Spec.ForProvider.DashboardRef,
			Selector:     cr.Spec.ForProvider.DashboardSelector,
			To:           reference.To{Managed: &v1alpha1.Dashboard{}, List: &v1alpha1.DashboardList{}},
			Extract:      ExtractDashboardUID(),
			Namespace:    cr.GetNamespace(),
		})
		if err == nil && rsp.ResolvedValue != "" {
			return rsp.ResolvedValue
		}
	}

	// Fallback: try to extract from external name (for deletion scenarios)
	return extractUIDFromExternalName(cr)
}

type external struct {
	client       *grafana.Client
	kube         client.Client
	orgID        int64
	dashboardUID string
}

func (e *external) Observe(ctx context.Context, mg resource.Managed) (managed.ExternalObservation, error) { //nolint:gocyclo
	cr, ok := mg.(*v1alpha1.DashboardPermission)
	if !ok {
		return managed.ExternalObservation{}, errors.New(errNotDashboardPermission)
	}

	// If no dashboard UID resolved, resource cannot exist
	if e.dashboardUID == "" {
		return managed.ExternalObservation{ResourceExists: false}, nil
	}

	// Check if the dashboard exists by trying to get its permissions
	permissions, err := e.client.GetDashboardPermissions(ctx, e.dashboardUID)
	if err != nil {
		return managed.ExternalObservation{}, errors.Wrap(err, "cannot get dashboard permissions")
	}
	if permissions == nil {
		// Dashboard doesn't exist
		return managed.ExternalObservation{ResourceExists: false}, nil
	}

	// Check if external name is set - if not and we have no desired permissions,
	// the resource doesn't exist yet (fresh create scenario)
	externalName := meta.GetExternalName(cr)
	expectedExternalName := formatExternalName(e.orgID, e.dashboardUID)

	// If we have no external name and no desired permissions, resource doesn't exist
	if externalName == "" && len(cr.Spec.ForProvider.Permissions) == 0 {
		return managed.ExternalObservation{ResourceExists: false}, nil
	}

	// For deletion: if the CR has a deletion timestamp and permissions are empty,
	// consider the resource deleted
	if cr.GetDeletionTimestamp() != nil && len(permissions) == 0 {
		return managed.ExternalObservation{ResourceExists: false}, nil
	}

	// Set external name if not set (recovery from create-pending)
	if externalName == "" || externalName != expectedExternalName {
		meta.SetExternalName(cr, expectedExternalName)
	}

	// Update status with observed values
	cr.Status.AtProvider.DashboardUID = &e.dashboardUID
	cr.Status.AtProvider.OrgID = &e.orgID
	cr.Status.AtProvider.ID = &expectedExternalName

	// Convert observed permissions to observation format
	observedPerms := make([]v1alpha1.PermissionItemObservation, 0, len(permissions))
	for _, p := range permissions {
		permName := grafana.PermissionLevelToName(p.Permission)
		obs := v1alpha1.PermissionItemObservation{
			Permission: &permName,
		}
		if p.Role != "" {
			obs.Role = &p.Role
		}
		if p.TeamID != 0 {
			obs.TeamID = &p.TeamID
		}
		if p.UserID != 0 {
			obs.UserID = &p.UserID
		}
		observedPerms = append(observedPerms, obs)
	}
	cr.Status.AtProvider.Permissions = observedPerms

	// Check if up to date by comparing desired vs observed permissions
	desired, err := e.resolvePermissions(ctx, cr)
	if err != nil {
		// An unresolvable teamRef must not be treated as drift: Update would
		// then strip the team's permission and leave it unapplied.
		return managed.ExternalObservation{}, err
	}
	isUpToDate := e.isUpToDate(desired, permissions)

	cr.Status.SetConditions(xpv1.Available())

	return managed.ExternalObservation{
		ResourceExists:   true,
		ResourceUpToDate: isUpToDate,
	}, nil
}

// resolvePermissions returns the spec's permissions with every teamRef and
// teamSelector resolved to a teamId, so the rest of the reconciler only ever
// deals with concrete IDs. An explicit teamId always wins over a reference.
func (e *external) resolvePermissions(ctx context.Context, cr *v1alpha1.DashboardPermission) ([]v1alpha1.PermissionItem, error) {
	items := make([]v1alpha1.PermissionItem, len(cr.Spec.ForProvider.Permissions))
	copy(items, cr.Spec.ForProvider.Permissions)

	for i := range items {
		p := &items[i]
		if p.TeamID != nil || (p.TeamRef == nil && p.TeamSelector == nil) {
			continue
		}
		teamID, err := common.ResolveTeamID(ctx, e.kube, cr, p.TeamRef, p.TeamSelector)
		if err != nil {
			return nil, err
		}
		p.TeamID = &teamID
		p.TeamRef, p.TeamSelector = nil, nil
	}

	return items, nil
}

func (e *external) isUpToDate(desired []v1alpha1.PermissionItem, observed []grafana.DashboardPermissionItem) bool {
	// Build sets for comparison
	desiredSet := make(map[string]int) // key -> permission level
	for _, p := range desired {
		key := e.permissionKey(p.Role, p.TeamID, p.UserID)
		desiredSet[key] = grafana.PermissionNameToLevel(p.Permission)
	}

	observedSet := make(map[string]int)
	for _, p := range observed {
		var role *string
		if p.Role != "" {
			role = &p.Role
		}
		var teamID *int64
		if p.TeamID != 0 {
			teamID = &p.TeamID
		}
		var userID *int64
		if p.UserID != 0 {
			userID = &p.UserID
		}
		key := e.permissionKey(role, teamID, userID)
		observedSet[key] = p.Permission
	}

	// Compare sets
	if len(desiredSet) != len(observedSet) {
		return false
	}

	for key, desiredLevel := range desiredSet {
		observedLevel, exists := observedSet[key]
		if !exists || desiredLevel != observedLevel {
			return false
		}
	}

	return true
}

func (e *external) permissionKey(role *string, teamID *int64, userID *int64) string {
	parts := []string{""}
	if role != nil {
		parts = append(parts, "role:"+*role)
	}
	if teamID != nil {
		parts = append(parts, "team:"+strconv.FormatInt(*teamID, 10))
	}
	if userID != nil {
		parts = append(parts, "user:"+strconv.FormatInt(*userID, 10))
	}
	sort.Strings(parts)
	return strings.Join(parts, "|")
}

func (e *external) Create(ctx context.Context, mg resource.Managed) (managed.ExternalCreation, error) {
	cr, ok := mg.(*v1alpha1.DashboardPermission)
	if !ok {
		return managed.ExternalCreation{}, errors.New(errNotDashboardPermission)
	}

	if e.dashboardUID == "" {
		return managed.ExternalCreation{}, errors.New(errMissingDashboard)
	}

	cr.Status.SetConditions(xpv1.Creating())

	items, err := e.resolvePermissions(ctx, cr)
	if err != nil {
		return managed.ExternalCreation{}, err
	}

	// Build permission request
	req := e.buildPermissionRequest(items)

	// Set permissions
	if err := e.client.SetDashboardPermissions(ctx, e.dashboardUID, req); err != nil {
		return managed.ExternalCreation{}, errors.Wrap(err, "cannot set dashboard permissions")
	}

	// Set external name
	meta.SetExternalName(cr, formatExternalName(e.orgID, e.dashboardUID))

	return managed.ExternalCreation{}, nil
}

func (e *external) Update(ctx context.Context, mg resource.Managed) (managed.ExternalUpdate, error) {
	cr, ok := mg.(*v1alpha1.DashboardPermission)
	if !ok {
		return managed.ExternalUpdate{}, errors.New(errNotDashboardPermission)
	}

	if e.dashboardUID == "" {
		return managed.ExternalUpdate{}, errors.New(errMissingDashboard)
	}

	items, err := e.resolvePermissions(ctx, cr)
	if err != nil {
		return managed.ExternalUpdate{}, err
	}

	// Build permission request
	req := e.buildPermissionRequest(items)

	// Set permissions (replaces all existing)
	if err := e.client.SetDashboardPermissions(ctx, e.dashboardUID, req); err != nil {
		return managed.ExternalUpdate{}, errors.Wrap(err, "cannot set dashboard permissions")
	}

	return managed.ExternalUpdate{}, nil
}

func (e *external) buildPermissionRequest(items []v1alpha1.PermissionItem) grafana.DashboardPermissionRequest {
	reqItems := make([]grafana.DashboardPermissionRequestItem, 0, len(items))

	for _, p := range items {
		item := grafana.DashboardPermissionRequestItem{
			Permission: grafana.PermissionNameToLevel(p.Permission),
		}
		if p.Role != nil {
			item.Role = *p.Role
		}
		if p.TeamID != nil {
			item.TeamID = *p.TeamID
		}
		if p.UserID != nil {
			item.UserID = *p.UserID
		}
		reqItems = append(reqItems, item)
	}

	return grafana.DashboardPermissionRequest{Items: reqItems}
}

func (e *external) Delete(ctx context.Context, mg resource.Managed) (managed.ExternalDelete, error) {
	cr, ok := mg.(*v1alpha1.DashboardPermission)
	if !ok {
		return managed.ExternalDelete{}, errors.New(errNotDashboardPermission)
	}

	// If dashboard UID is empty, nothing to delete
	if e.dashboardUID == "" {
		return managed.ExternalDelete{}, nil
	}

	cr.Status.SetConditions(xpv1.Deleting())

	// Set empty permissions to remove all
	req := grafana.DashboardPermissionRequest{Items: []grafana.DashboardPermissionRequestItem{}}

	if err := e.client.SetDashboardPermissions(ctx, e.dashboardUID, req); err != nil {
		return managed.ExternalDelete{}, errors.Wrap(err, "cannot remove dashboard permissions")
	}

	return managed.ExternalDelete{}, nil
}

func (e *external) Disconnect(ctx context.Context) error {
	return nil
}
