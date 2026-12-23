// Copyright SAP SE
// SPDX-License-Identifier: Apache-2.0

package nova

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/flavors"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/migrations"
	"github.com/gophercloud/gophercloud/v2/openstack/compute/v2/servers"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// OpenStackClient abstracts the OpenStack Nova API as far as this controller
// needs it: it lists the current Nova servers for polling and fetches individual
// servers so the controller can reconcile them against the VirtualMachine CRDs.
//
// Servers are returned as gophercloud's own servers.Server; the controller
// reads the fields it needs directly (ID, Status, OS-EXT-* extended
// attributes) rather than going through a translation layer.
type OpenStackClient interface {
	// FetchServers returns all non-deleted Nova servers as they exist right
	// now, including SHUTOFF servers. Power state must not filter out VMs that
	// still occupy a host and need capacity accounting or rescheduling. The poll
	// loop diffs this snapshot against the VM CRDs to decide which uuids to enqueue.
	FetchServers(ctx context.Context) ([]servers.Server, error)

	// FetchServer returns the current state of a single Nova server by uuid.
	// found is false (with a nil error) when Nova has no such server, which the
	// reconciler treats as "the server is gone". Reconcile calls this to get
	// authoritative per-server state rather than relying on the bulk snapshot.
	FetchServer(ctx context.Context, uuid string) (server *servers.Server, found bool, err error)

	// FetchFlavor returns the Nova flavor with the given id, including its extra
	// specs. The sync controller uses it on the create path to resolve a server's
	// vCPU, RAM, and hypervisor type. Extra specs are fetched explicitly (not read
	// off the Get response) because flavor Get/List only embed extra_specs at
	// microversion >=2.61.
	FetchFlavor(ctx context.Context, id string) (*flavors.Flavor, error)

	// FetchFlavorByName returns the Nova flavor with the given name, including
	// its extra specs, or nil (with a nil error) if there is none. Reconcile uses
	// it to resolve the flavor Nova embeds in servers from microversion 2.47 on,
	// which carries the flavor name but no id.
	FetchFlavorByName(ctx context.Context, name string) (*flavors.Flavor, error)
	// FetchFlavors lists all flavors (public + private) with their extra specs,
	// keyed by flavor id. The poll loop uses it to filter out servers whose flavor
	// is not a hypervisor type this operator manages, before enqueuing.
	FetchFlavors(ctx context.Context) (map[string]*flavors.Flavor, error)

	// LiveMigrateServer asks Nova to live migrate the server (os-migrateLive).
	// A nil host lets the Nova scheduler pick the destination; a nil
	// blockMigration lets Nova decide ("auto").
	LiveMigrateServer(ctx context.Context, uuid string, host *string, blockMigration *bool) error

	// MigrateServer asks Nova to cold migrate the server (migrate). A nil host
	// lets the Nova scheduler pick the destination.
	MigrateServer(ctx context.Context, uuid string, host *string) error

	// EvacuateServer asks Nova to evacuate the server from its (down) host
	// (evacuate). A nil host lets the Nova scheduler pick the destination.
	EvacuateServer(ctx context.Context, uuid string, host *string) error

	// ConfirmResize confirms a finished cold migration (confirmResize).
	ConfirmResize(ctx context.Context, uuid string) error

	// ListMigrations lists Nova migration records (os-migrations) matching
	// opts, following pagination.
	ListMigrations(ctx context.Context, opts migrations.ListOpts) ([]migrations.Migration, error)
}

// Nova microversions the migration calls are pinned to, independent of the
// configured default microversion.
const (
	// microversionLiveMigrate is the first version accepting "auto" for
	// block_migration while still allowing a host to be passed (force was
	// added in 2.30 but is never sent).
	microversionLiveMigrate = "2.30"
	// microversionMigrate is the first version accepting a host for migrate.
	microversionMigrate = "2.56"
	// microversionEvacuate drops onSharedStorage and force from evacuate while
	// keeping the original power state of the server (2.95 changed that).
	microversionEvacuate = "2.68"
	// microversionMigrations is the first version returning uuid, user and
	// project on migrations and supporting the related filters.
	microversionMigrations = "2.80"
)

// IsNovaClientError reports whether err is a Nova API response with a 4xx
// status code (except 401, which is an auth problem of the operator), i.e. Nova
// rejected the request and repeating it as-is will not help.
func IsNovaClientError(err error) bool {
	var codeErr gophercloud.ErrUnexpectedResponseCode
	if !errors.As(err, &codeErr) {
		return false
	}
	return codeErr.Actual >= 400 && codeErr.Actual < 500 && codeErr.Actual != http.StatusUnauthorized
}

// OpenStackClientConfig supplies everything NewOpenStackClient needs to reach
// Nova: the technical user's Keystone credentials, the service-catalog
// endpoint to use, the Nova microversion, and an optional custom HTTP client
// (e.g. to trust a specific CA bundle). Field tags mirror the OpenStack CLI
// environment variables so the config can be loaded straight from JSON.
type OpenStackClientConfig struct {
	// URL is the Keystone identity endpoint (OS_AUTH_URL).
	URL string `json:"url"`
	// Availability selects which service-catalog endpoint to talk to:
	// "public", "internal", or "admin". Defaults to "public" when empty.
	Availability gophercloud.Availability `json:"availability"`
	// OSUsername is the OpenStack username (OS_USERNAME).
	OSUsername string `json:"username"`
	// OSPassword is the OpenStack password (OS_PASSWORD).
	OSPassword string `json:"password"`
	// OSProjectName is the OpenStack project name (OS_PROJECT_NAME).
	OSProjectName string `json:"projectName"`
	// OSUserDomainName is the OpenStack user domain name (OS_USER_DOMAIN_NAME).
	OSUserDomainName string `json:"userDomainName"`
	// OSProjectDomainName is the OpenStack project domain name
	// (OS_PROJECT_DOMAIN_NAME).
	OSProjectDomainName string `json:"projectDomainName"`

	// Region is the OpenStack region whose Nova endpoint to use (OS_REGION_NAME).
	// Required: the operator writes it to Spec.Region of VirtualMachines created
	// from Nova state and refuses to start when it is empty.
	Region string `json:"region,omitempty"`

	// Microversion is the Nova API microversion to request, e.g. "2.66". Empty
	// means the provider default. A recent microversion is needed for the
	// extended server attributes (task_state, vm_state, host) the controller
	// relies on.
	Microversion string `json:"microversion,omitempty"`

	// HTTPClient configures the underlying HTTP client, e.g. a client TLS
	// certificate or trusting a self-signed server certificate. The zero value
	// yields a plain client.
	HTTPClient HTTPClientConfig `json:"httpClient,omitempty"`
}

// openStackClient is the default OpenStackClient, backed by gophercloud.
//
// Each FetchServers call lists all current servers across every project. There
// is deliberately no incremental changes-since bookkeeping or local cache: the
// controller computes what changed by diffing this snapshot against the VM
// CRDs, which also lets it detect CRDs whose Nova server no longer exists
// (they simply will not appear in the snapshot).
type openStackClient struct {
	compute *gophercloud.ServiceClient
}

// Compile-time assertion that openStackClient satisfies the interface.
var _ OpenStackClient = (*openStackClient)(nil)

// authOptions maps the config onto gophercloud's auth options for the technical
// user, scoped to the configured project and domain.
func (cfg OpenStackClientConfig) authOptions() gophercloud.AuthOptions {
	return gophercloud.AuthOptions{
		IdentityEndpoint: cfg.URL,
		Username:         cfg.OSUsername,
		Password:         cfg.OSPassword,
		DomainName:       cfg.OSUserDomainName,
		// We hold a long-running client, so let gophercloud transparently
		// re-authenticate when the token expires.
		AllowReauth: true,
		Scope: &gophercloud.AuthScope{
			ProjectName: cfg.OSProjectName,
			DomainName:  cfg.OSProjectDomainName,
		},
	}
}

// NewOpenStackClient authenticates the technical user against Keystone and
// returns an OpenStackClient talking to the configured Nova endpoint.
func NewOpenStackClient(ctx context.Context, cfg OpenStackClientConfig) (OpenStackClient, error) {
	authOpts := cfg.authOptions()

	provider, err := openstack.NewClient(authOpts.IdentityEndpoint)
	if err != nil {
		return nil, fmt.Errorf("creating openstack provider client: %w", err)
	}

	// Install a custom HTTP client so we can trust a specific CA bundle,
	// present a client certificate, and tag requests with our User-Agent.
	httpClient, err := NewHTTPClient(ctx, cfg.HTTPClient)
	if err != nil {
		return nil, fmt.Errorf("configuring openstack http client: %w", err)
	}
	provider.HTTPClient = *httpClient

	if err := openstack.Authenticate(ctx, provider, authOpts); err != nil {
		return nil, fmt.Errorf("authenticating with openstack: %w", err)
	}

	compute, err := openstack.NewComputeV2(provider, gophercloud.EndpointOpts{
		Region:       cfg.Region,
		Availability: cfg.Availability,
	})
	if err != nil {
		return nil, fmt.Errorf("creating nova compute client: %w", err)
	}
	if cfg.Microversion != "" {
		compute.Microversion = cfg.Microversion
	}

	return &openStackClient{compute: compute}, nil
}

// FetchServers lists all non-deleted Nova servers across all projects.
//
// It walks Nova's pagination by hand rather than through
// gophercloud's servers.List(...).AllPages. AllPages accumulates every raw page
// body and only extracts at the end; on clouds with many thousands of servers
// that retains the full response set in memory at once, which we observed
// leaking in another service. Here each page is decoded straight into the
// result slice and its body closed before the next request, so only the
// servers themselves (not their intermediate page bodies) are held.
//
// The technical user watches servers across all projects, so we request with
// all_tenants. Nova excludes deleted servers by default, which is exactly the
// live snapshot we want. Duplicate IDs across page boundaries (possible when
// the server set shifts mid-walk) are dropped so callers never see the same
// uuid twice.
func (c *openStackClient) FetchServers(ctx context.Context) ([]servers.Server, error) {
	log := logf.FromContext(ctx)

	// ResourceBaseURL ends with a "/", so this yields e.g.
	// ".../compute/v2.1/servers/detail?all_tenants=true".
	initialURL := c.compute.ResourceBaseURL() + "servers/detail?all_tenants=true"
	nextURL := &initialURL

	var allServers []servers.Server
	seen := make(map[string]struct{})

	for nextURL != nil {
		page, next, err := c.fetchServerPage(ctx, *nextURL)
		if err != nil {
			return nil, err
		}
		for _, s := range page {
			if _, ok := seen[s.ID]; ok {
				log.V(1).Info("skipping duplicate nova server", "id", s.ID)
				continue
			}
			seen[s.ID] = struct{}{}
			allServers = append(allServers, s)
		}
		nextURL = next
	}

	return allServers, nil
}

// fetchServerPage fetches and decodes a single page of the detailed server
// listing at url, returning the servers on that page and the URL of the next
// page (nil when url is the last page). The response body is read and closed
// before returning so no per-page state outlives the call.
//
// Because the request is dispatched with the plain HTTPClient rather than
// through gophercloud's ServiceClient.Request, gophercloud's own reauth-on-401
// handling (which only runs inside ProviderClient.doRequest) never fires here.
// AllowReauth on its own does nothing for this path: it merely installs a
// ReauthFunc that doRequest would have called. We therefore replicate that
// handling ourselves — on a 401 we reauthenticate once (passing the token we
// just used, so concurrent callers coalesce into a single reauth instead of
// stampeding Keystone) and retry with the fresh token. Without this the token
// cached at client creation is used forever and expires silently: FetchServers
// is the hot poll path and cannot rely on a gophercloud-backed single-server or
// flavor fetch to trigger a renew.
func (c *openStackClient) fetchServerPage(ctx context.Context, url string) ([]servers.Server, *string, error) {
	resp, err := c.doServerPageRequest(ctx, url)
	if err != nil {
		return nil, nil, fmt.Errorf("listing nova servers: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		// Our token has (probably) expired. Reauthenticate and retry once. We
		// pass the token we just tried as the "previous" token: if another
		// goroutine already refreshed it in the meantime, Reauthenticate skips
		// the Keystone round-trip and we simply retry with the newer token.
		resp.Body.Close()
		if err := c.compute.Reauthenticate(ctx, c.compute.Token()); err != nil {
			return nil, nil, fmt.Errorf("reauthenticating with openstack: %w", err)
		}
		resp, err = c.doServerPageRequest(ctx, url)
		if err != nil {
			return nil, nil, fmt.Errorf("listing nova servers after reauth: %w", err)
		}
		defer resp.Body.Close()
	}

	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("listing nova servers: unexpected status code %d", resp.StatusCode)
	}

	// servers.Server has a custom UnmarshalJSON, so decoding into it here is
	// equivalent to servers.ExtractServers over an AllPages result.
	var list struct {
		Servers []servers.Server `json:"servers"`
		Links   []struct {
			Rel  string `json:"rel"`
			Href string `json:"href"`
		} `json:"servers_links"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return nil, nil, fmt.Errorf("decoding nova servers: %w", err)
	}

	var next *string
	for _, link := range list.Links {
		if link.Rel == "next" {
			href := link.Href
			next = &href
			break
		}
	}
	return list.Servers, next, nil
}

// doServerPageRequest builds and dispatches a single GET for a server-listing
// page, stamping the request with the current auth token at call time. It is
// called once per attempt so that a retry after reauthentication picks up the
// freshly issued token rather than the one that just 401'd.
func (c *openStackClient) doServerPageRequest(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("building nova servers request: %w", err)
	}
	req.Header.Set("X-Auth-Token", c.compute.Token())
	if c.compute.Microversion != "" {
		req.Header.Set("X-OpenStack-Nova-API-Version", c.compute.Microversion)
	}
	return c.compute.HTTPClient.Do(req)
}

// FetchServer returns the current state of a single Nova server by uuid.
//
// It uses GET /servers/{uuid}; cross-project access depends on the technical
// user's Nova policy permissions, not the list-only all_tenants parameter.
// A 404 is reported as (nil, false, nil). Other failures are returned for retry
// rather than mistaken for a deletion. Any returned DELETED status is preserved
// so the controller can record it for GarbageCollector's deferred-deletion path.
func (c *openStackClient) FetchServer(ctx context.Context, uuid string) (*servers.Server, bool, error) {
	server, err := servers.Get(ctx, c.compute, uuid).Extract()
	if gophercloud.ResponseCodeIs(err, http.StatusNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("getting nova server %s: %w", uuid, err)
	}
	return server, true, nil
}

// FetchFlavor returns the Nova flavor with the given id, including its extra
// specs (fetched separately so correctness does not depend on microversion >=2.61
// embedding extra_specs in the Get response).
func (c *openStackClient) FetchFlavor(ctx context.Context, id string) (*flavors.Flavor, error) {
	flavor, err := flavors.Get(ctx, c.compute, id).Extract()
	if err != nil {
		return nil, fmt.Errorf("getting nova flavor %s: %w", id, err)
	}
	specs, err := flavors.ListExtraSpecs(ctx, c.compute, id).Extract()
	if err != nil {
		return nil, fmt.Errorf("getting extra specs for nova flavor %s: %w", id, err)
	}
	flavor.ExtraSpecs = specs
	return flavor, nil
}

// FetchFlavorByName lists all flavors (Nova cannot filter them by name) and
// returns the one with the given name, with its extra specs fetched separately
// as in FetchFlavor. Flavor names are unique in Nova.
func (c *openStackClient) FetchFlavorByName(ctx context.Context, name string) (*flavors.Flavor, error) {
	pages, err := flavors.ListDetail(c.compute, flavors.ListOpts{AccessType: flavors.AllAccess}).AllPages(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing nova flavors: %w", err)
	}
	list, err := flavors.ExtractFlavors(pages)
	if err != nil {
		return nil, fmt.Errorf("extracting nova flavors: %w", err)
	}
	for i := range list {
		if list[i].Name != name {
			continue
		}
		flavor := list[i]
		specs, err := flavors.ListExtraSpecs(ctx, c.compute, flavor.ID).Extract()
		if err != nil {
			return nil, fmt.Errorf("getting extra specs for nova flavor %s: %w", flavor.ID, err)
		}
		flavor.ExtraSpecs = specs
		return &flavor, nil
	}
	return nil, nil
}

// FetchFlavors lists all flavors (public + private, across all projects — the
// technical user is an admin) and resolves each flavor's extra specs, returning
// them keyed by id. Extra specs are fetched per flavor via ListExtraSpecs rather
// than read off the list response, which only embeds them at microversion >=2.61.
//
// Flavor sets are small and stable, so listing via AllPages here is fine — unlike
// the server listing, there is no large-response memory concern to hand-paginate
// around.
func (c *openStackClient) FetchFlavors(ctx context.Context) (map[string]*flavors.Flavor, error) {
	pages, err := flavors.ListDetail(c.compute, flavors.ListOpts{AccessType: flavors.AllAccess}).AllPages(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing nova flavors: %w", err)
	}
	list, err := flavors.ExtractFlavors(pages)
	if err != nil {
		return nil, fmt.Errorf("extracting nova flavors: %w", err)
	}

	out := make(map[string]*flavors.Flavor, len(list))
	for i := range list {
		flavor := list[i]
		specs, err := flavors.ListExtraSpecs(ctx, c.compute, flavor.ID).Extract()
		if err != nil {
			return nil, fmt.Errorf("getting extra specs for nova flavor %s: %w", flavor.ID, err)
		}
		flavor.ExtraSpecs = specs
		out[flavor.ID] = &flavor
	}
	return out, nil
}

// withMicroversion returns a shallow copy of the compute client that requests
// the given microversion, leaving the shared client untouched.
func (c *openStackClient) withMicroversion(microversion string) *gophercloud.ServiceClient {
	sc := *c.compute
	sc.Microversion = microversion
	return &sc
}

// serverAction posts a server action body to /servers/{uuid}/action.
func (c *openStackClient) serverAction(ctx context.Context, sc *gophercloud.ServiceClient, uuid string, body any, okCodes ...int) error {
	resp, err := sc.Post(ctx, sc.ServiceURL("servers", uuid, "action"), body, nil, &gophercloud.RequestOpts{
		OkCodes: okCodes,
	})
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	return err
}

// LiveMigrateServer posts os-migrateLive. The body is built by hand because
// block_migration is required (and may be "auto") at the pinned microversion,
// which gophercloud's LiveMigrateOpts cannot express.
func (c *openStackClient) LiveMigrateServer(ctx context.Context, uuid string, host *string, blockMigration *bool) error {
	var block any = "auto"
	if blockMigration != nil {
		block = *blockMigration
	}
	body := map[string]any{"os-migrateLive": map[string]any{
		"host":            host, // null lets the scheduler pick.
		"block_migration": block,
	}}
	if err := c.serverAction(ctx, c.withMicroversion(microversionLiveMigrate), uuid, body, http.StatusAccepted); err != nil {
		return fmt.Errorf("live migrating nova server %s: %w", uuid, err)
	}
	return nil
}

// MigrateServer posts migrate, optionally with a target host.
func (c *openStackClient) MigrateServer(ctx context.Context, uuid string, host *string) error {
	var opts any // {"migrate": null} lets the scheduler pick.
	if host != nil {
		opts = map[string]any{"host": *host}
	}
	body := map[string]any{"migrate": opts}
	if err := c.serverAction(ctx, c.withMicroversion(microversionMigrate), uuid, body, http.StatusAccepted); err != nil {
		return fmt.Errorf("migrating nova server %s: %w", uuid, err)
	}
	return nil
}

// EvacuateServer posts evacuate, optionally with a target host.
func (c *openStackClient) EvacuateServer(ctx context.Context, uuid string, host *string) error {
	opts := map[string]any{}
	if host != nil {
		opts["host"] = *host
	}
	body := map[string]any{"evacuate": opts}
	if err := c.serverAction(ctx, c.withMicroversion(microversionEvacuate), uuid, body, http.StatusOK, http.StatusAccepted); err != nil {
		return fmt.Errorf("evacuating nova server %s: %w", uuid, err)
	}
	return nil
}

// ConfirmResize posts confirmResize for a server in VERIFY_RESIZE.
func (c *openStackClient) ConfirmResize(ctx context.Context, uuid string) error {
	body := map[string]any{"confirmResize": nil}
	if err := c.serverAction(ctx, c.compute, uuid, body, http.StatusNoContent); err != nil {
		return fmt.Errorf("confirming resize of nova server %s: %w", uuid, err)
	}
	return nil
}

// ListMigrations lists os-migrations at the pinned microversion and follows the
// migrations_links pagination Nova returns when a page is full (gophercloud's
// migrations.List treats the listing as a single page).
func (c *openStackClient) ListMigrations(ctx context.Context, opts migrations.ListOpts) ([]migrations.Migration, error) {
	sc := c.withMicroversion(microversionMigrations)
	query, err := opts.ToMigrationsListQuery()
	if err != nil {
		return nil, fmt.Errorf("building nova migrations query: %w", err)
	}
	url := sc.ServiceURL("os-migrations") + query

	var all []migrations.Migration
	seen := make(map[int64]struct{})
	for url != "" {
		var page struct {
			Migrations []migrations.Migration `json:"migrations"`
			Links      []struct {
				Rel  string `json:"rel"`
				Href string `json:"href"`
			} `json:"migrations_links"`
		}
		resp, err := sc.Get(ctx, url, &page, &gophercloud.RequestOpts{OkCodes: []int{http.StatusOK}})
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		if err != nil {
			return nil, fmt.Errorf("listing nova migrations: %w", err)
		}
		added := 0
		for _, m := range page.Migrations {
			if _, ok := seen[m.ID]; ok {
				continue
			}
			seen[m.ID] = struct{}{}
			all = append(all, m)
			added++
		}
		url = ""
		if added == 0 {
			break // Guard against a next link that does not advance.
		}
		for _, link := range page.Links {
			if link.Rel == "next" {
				url = link.Href
				break
			}
		}
	}
	return all, nil
}
