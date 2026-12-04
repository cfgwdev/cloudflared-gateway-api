package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	cfgwv1 "github.com/cfgwdev/cloudflared-gateway-api/apis/v1alpha1"
	"github.com/cloudflare/cloudflare-go"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"k8s.io/utils/ptr"
)

// accessAPIServer stands in for the Cloudflare API. A cloudflare.API pointed at a
// local httptest server is not a Cloudflare call: it exercises the real request
// paths and response shapes, so the ownership guards in cloudflareProvisioner
// become observable without touching the account.
type accessAPIServer struct {
	mu   sync.Mutex
	seen []string

	// tags is what the account holds when the test starts; a create appends.
	tags []string
	// apps is what the account holds when the test starts.
	apps []cloudflare.AccessApplication
	// updates is the payload of every application update, decoded. The update
	// path is where an application-level knob silently reverts to its Cloudflare
	// default, so the payload has to be observable and not just the request.
	updates []cloudflare.UpdateAccessApplicationParams
}

func (s *accessAPIServer) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen...)
}

// applicationUpdates returns the decoded body of every application update, in
// the order the provisioner sent them.
func (s *accessAPIServer) applicationUpdates() []cloudflare.UpdateAccessApplicationParams {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]cloudflare.UpdateAccessApplicationParams(nil), s.updates...)
}

// applicationWrites returns the recorded requests that would change or remove an
// Access application — creates, updates, deletes and policy writes — so a test can
// assert that a guarded application was not touched.
func (s *accessAPIServer) applicationWrites() []string {
	var writes []string
	for _, request := range s.requests() {
		if !strings.HasSuffix(request, "/access/apps") && !strings.Contains(request, "/access/apps/") {
			continue
		}
		if strings.HasPrefix(request, http.MethodGet+" ") {
			continue
		}
		writes = append(writes, request)
	}
	return writes
}

func (s *accessAPIServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.seen = append(s.seen, r.Method+" "+r.URL.Path)
	s.mu.Unlock()

	path := strings.TrimPrefix(r.URL.Path, "/accounts/acc-1")

	switch {
	case path == "/access/tags" && r.Method == http.MethodGet:
		tags := make([]map[string]any, 0, len(s.tags))
		for _, name := range s.tags {
			tags = append(tags, map[string]any{"name": name, "app_count": 0})
		}
		writeAccessResult(w, http.StatusOK, tags, len(tags))

	case path == "/access/tags" && r.Method == http.MethodPost:
		var params cloudflare.CreateAccessTagParams
		_ = json.NewDecoder(r.Body).Decode(&params)
		s.mu.Lock()
		s.tags = append(s.tags, params.Name)
		s.mu.Unlock()
		writeAccessResult(w, http.StatusOK, map[string]any{"name": params.Name}, 1)

	case path == "/access/apps" && r.Method == http.MethodGet:
		writeAccessResult(w, http.StatusOK, s.apps, len(s.apps))

	case path == "/access/apps" && r.Method == http.MethodPost:
		var params cloudflare.CreateAccessApplicationParams
		_ = json.NewDecoder(r.Body).Decode(&params)
		created := cloudflare.AccessApplication{ID: "created-app", Domain: params.Domain, Name: params.Name, Tags: params.Tags}
		writeAccessResult(w, http.StatusOK, created, 1)

	case strings.HasSuffix(path, "/policies") && r.Method == http.MethodGet:
		writeAccessResult(w, http.StatusOK, []cloudflare.AccessPolicy{}, 0)

	case strings.HasSuffix(path, "/policies") && r.Method == http.MethodPost:
		var params cloudflare.CreateAccessPolicyParams
		_ = json.NewDecoder(r.Body).Decode(&params)
		writeAccessResult(w, http.StatusOK, cloudflare.AccessPolicy{ID: "created-policy", Name: params.Name}, 1)

	case r.Method == http.MethodPut:
		var params cloudflare.UpdateAccessApplicationParams
		_ = json.NewDecoder(r.Body).Decode(&params)
		s.mu.Lock()
		s.updates = append(s.updates, params)
		s.mu.Unlock()
		writeAccessResult(w, http.StatusOK, cloudflare.AccessApplication{ID: params.ID, Domain: params.Domain}, 1)

	case r.Method == http.MethodDelete:
		writeAccessResult(w, http.StatusOK, map[string]any{"id": "deleted"}, 1)

	default:
		http.Error(w, "unexpected request "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	}
}

// writeAccessResult writes the envelope the Cloudflare client expects, including
// the pagination counts its list helpers trust.
func writeAccessResult(w http.ResponseWriter, status int, result any, total int) {
	body := map[string]any{
		"success":  true,
		"errors":   []any{},
		"messages": []any{},
		"result":   result,
		"result_info": map[string]any{
			"page":        1,
			"per_page":    total,
			"count":       total,
			"total_count": total,
			"total_pages": 1,
		},
	}
	if total == 0 {
		// A page size of zero would make the client's pagination helpers divide
		// by zero; an empty collection reports the default page size instead.
		body["result_info"] = map[string]any{
			"page": 1, "per_page": 50, "count": 0, "total_count": 0, "total_pages": 0,
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// testAccessProvisioner returns the Cloudflare-backed provisioner wired to a local
// server holding the given account state.
func testAccessProvisioner(t *testing.T, server *accessAPIServer) *cloudflareProvisioner {
	t.Helper()
	SetClusterIdentity("cluster-x")

	local := httptest.NewServer(server)
	t.Cleanup(local.Close)

	api, err := cloudflare.NewWithAPIToken("test-token", cloudflare.BaseURL(local.URL))
	require.NoError(t, err)

	provisioner, ok := NewCloudflareProvisioner(logr.Discard(), api, "acc-1", "").(*cloudflareProvisioner)
	require.True(t, ok)
	return provisioner
}

// accessOwnedApp is the application this installation would have created for
// hostname.
func accessOwnedApp(id, hostname string) cloudflare.AccessApplication {
	return cloudflare.AccessApplication{
		ID:     id,
		Domain: hostname,
		Name:   "cfgw: " + hostname,
		Type:   cloudflare.SelfHosted,
		Tags:   AccessOwnershipTags(),
	}
}

func accessForeignApp(id, hostname string) cloudflare.AccessApplication {
	app := accessOwnedApp(id, hostname)
	app.Tags = []string{accessManagedTag, accessClusterTagPrefix + "deadbeef"}
	return app
}

func allowEveryoneSpec() cfgwv1.AccessPolicySpec {
	return cfgwv1.AccessPolicySpec{Rules: []cfgwv1.AccessRule{{
		Decision: cfgwv1.AccessDecisionAllow,
		Everyone: ptr.To(true),
	}}}
}

// Taking an application over would change another installation's traffic, so a
// foreign-tagged application at the hostname is an error and the request must not
// reach the application: no create, no update, no policy rewrite.
func TestEnsureAccessAppRefusesAForeignApplication(t *testing.T) {
	server := &accessAPIServer{
		tags: AccessOwnershipTags(),
		apps: []cloudflare.AccessApplication{accessForeignApp("foreign", "app.example.com")},
	}
	provisioner := testAccessProvisioner(t, server)

	err := provisioner.EnsureAccessApp(context.Background(), "app.example.com", allowEveryoneSpec())

	require.Error(t, err)
	require.Contains(t, err.Error(), "not owned by this installation")
	require.Empty(t, server.applicationWrites(), "a foreign application must not be written to")
}

// Deleting another installation's application would remove the protection it
// provides, so it is left alone and reported as success: there is nothing of ours
// to delete.
func TestDeleteAccessAppLeavesAForeignApplication(t *testing.T) {
	server := &accessAPIServer{
		tags: AccessOwnershipTags(),
		apps: []cloudflare.AccessApplication{accessForeignApp("foreign", "app.example.com")},
	}
	provisioner := testAccessProvisioner(t, server)

	require.NoError(t, provisioner.DeleteAccessApp(context.Background(), "app.example.com"))
	require.Empty(t, server.applicationWrites(), "a foreign application must not be deleted")
}

// The guard must not be a blanket refusal: an application this installation owns is
// updated in place and its policies replaced.
func TestEnsureAccessAppUpdatesAnOwnedApplication(t *testing.T) {
	server := &accessAPIServer{
		tags: AccessOwnershipTags(),
		apps: []cloudflare.AccessApplication{accessOwnedApp("ours", "app.example.com")},
	}
	provisioner := testAccessProvisioner(t, server)

	require.NoError(t, provisioner.EnsureAccessApp(context.Background(), "app.example.com", allowEveryoneSpec()))

	writes := server.applicationWrites()
	require.Contains(t, writes, http.MethodPut+" /accounts/acc-1/access/apps/ours")
	require.Contains(t, writes, http.MethodPost+" /accounts/acc-1/access/apps/ours/policies")
	require.NotContains(t, writes, http.MethodPost+" /accounts/acc-1/access/apps")
}

// An owned application is updated in place rather than recreated, so the update
// payload is the only place an application-level knob reaches Cloudflare. Copying
// a hand-picked subset of buildAccessApp's fields there reverted every knob the
// subset missed on the second reconcile.
func TestEnsureAccessAppUpdateReplaysApplicationKnobs(t *testing.T) {
	server := &accessAPIServer{}
	provisioner := testAccessProvisioner(t, server)
	// The ownership tags derive from the cluster identity the provisioner sets,
	// so the account state is populated after it exists.
	server.tags = AccessOwnershipTags()
	server.apps = []cloudflare.AccessApplication{accessOwnedApp("ours", "app.example.com")}

	spec := allowEveryoneSpec()
	spec.AllowedIDPs = []string{"idp-1", "idp-2"}
	spec.SameSiteCookieAttribute = ptr.To("strict")
	spec.CustomDenyMessage = ptr.To("ask the platform team")

	require.NoError(t, provisioner.EnsureAccessApp(context.Background(), "app.example.com", spec))

	updates := server.applicationUpdates()
	require.Len(t, updates, 1, "the owned application is updated exactly once")
	require.Equal(t, "ours", updates[0].ID, "the update targets the existing application")
	require.Equal(t, []string{"idp-1", "idp-2"}, updates[0].AllowedIdps)
	require.Equal(t, "strict", updates[0].SameSiteCookieAttribute)
	require.Equal(t, "ask the platform team", updates[0].CustomDenyMessage)
}

// buildAccessApp decides what an application is; the update path replays all of
// it, or a knob silently reverts to its Cloudflare default on the second
// reconcile. Comparing the two payloads' JSON keys — instead of listing the knobs
// here — is what turns a future knob forgotten in the update mapping into a red
// test rather than a silent production drift.
func TestAccessAppUpdateReplaysEveryCreateField(t *testing.T) {
	server := &accessAPIServer{}
	provisioner := testAccessProvisioner(t, server)
	server.tags = AccessOwnershipTags()
	server.apps = []cloudflare.AccessApplication{accessOwnedApp("ours", "app.example.com")}

	spec := everyAccessAppKnobSpec()
	require.NoError(t, provisioner.EnsureAccessApp(context.Background(), "app.example.com", spec))

	updates := server.applicationUpdates()
	require.Len(t, updates, 1, "the owned application is updated exactly once")

	// id names the application being replaced and is absent from a create;
	// policies are owned by replaceAccessPolicies and deliberately unset here.
	require.Equal(t,
		accessParamsKeys(t, buildAccessApp("app.example.com", spec), "id", "policies"),
		accessParamsKeys(t, updates[0], "id", "policies"),
	)
}

// everyAccessAppKnobSpec sets every application-level knob the CRD exposes, so a
// field added to buildAccessApp but not to the update mapping shows up as a
// payload difference.
func everyAccessAppKnobSpec() cfgwv1.AccessPolicySpec {
	spec := allowEveryoneSpec()
	spec.SessionDuration = ptr.To("12h")
	spec.AllowedIDPs = []string{"idp-1", "idp-2"}
	spec.AutoRedirectToIdentity = ptr.To(true)
	spec.EnableBindingCookie = ptr.To(true)
	spec.HTTPOnlyCookieAttribute = ptr.To(false)
	spec.SameSiteCookieAttribute = ptr.To("lax")
	spec.CORS = &cfgwv1.AccessCORS{
		AllowedMethods:   []string{http.MethodGet},
		AllowedOrigins:   []string{"https://portal.example.com"},
		AllowedHeaders:   []string{"X-Request-Id"},
		AllowAllMethods:  true,
		AllowAllHeaders:  true,
		AllowAllOrigins:  true,
		AllowCredentials: true,
		MaxAge:           600,
	}
	spec.CustomDenyMessage = ptr.To("ask the platform team")
	spec.CustomDenyURL = ptr.To("https://denied.example.com")
	spec.AppLauncherVisible = ptr.To(false)
	spec.SkipInterstitial = ptr.To(true)
	return spec
}

// accessParamsKeys returns the JSON keys a params struct actually sends, sorted. A
// nil pointer and an unset field mean the same thing to Cloudflare, so a key whose
// value is null is not counted as sent.
func accessParamsKeys(t *testing.T, params any, omit ...string) []string {
	t.Helper()
	encoded, err := json.Marshal(params)
	require.NoError(t, err)
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &fields))

	skipped := make(map[string]bool, len(omit))
	for _, key := range omit {
		skipped[key] = true
	}
	keys := make([]string, 0, len(fields))
	for key, value := range fields {
		if skipped[key] || string(value) == "null" {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// An application this installation owns is deleted, and one that is already gone is
// a success rather than an error.
func TestDeleteAccessAppDeletesAnOwnedApplication(t *testing.T) {
	server := &accessAPIServer{
		tags: AccessOwnershipTags(),
		apps: []cloudflare.AccessApplication{accessOwnedApp("ours", "app.example.com")},
	}
	provisioner := testAccessProvisioner(t, server)

	require.NoError(t, provisioner.DeleteAccessApp(context.Background(), "app.example.com"))
	require.Equal(t, []string{http.MethodDelete + " /accounts/acc-1/access/apps/ours"}, server.applicationWrites())

	empty := testAccessProvisioner(t, &accessAPIServer{tags: AccessOwnershipTags()})
	require.NoError(t, empty.DeleteAccessApp(context.Background(), "app.example.com"))
}

// Cloudflare rejects an application whose tags do not exist yet (error 12130), so
// the ownership tags are created before the application that references them.
func TestEnsureAccessAppCreatesOwnershipTagsBeforeTheApplication(t *testing.T) {
	server := &accessAPIServer{}
	provisioner := testAccessProvisioner(t, server)

	require.NoError(t, provisioner.EnsureAccessApp(context.Background(), "app.example.com", allowEveryoneSpec()))

	requests := server.requests()
	tagCreates := 0
	firstApplicationCreate := -1
	for index, request := range requests {
		switch request {
		case http.MethodPost + " /accounts/acc-1/access/tags":
			tagCreates++
		case http.MethodPost + " /accounts/acc-1/access/apps":
			if firstApplicationCreate < 0 {
				firstApplicationCreate = index
			}
		}
	}

	require.Equal(t, 2, tagCreates, "both ownership tags are created")
	require.NotEqual(t, -1, firstApplicationCreate)
	for index, request := range requests {
		if request != http.MethodPost+" /accounts/acc-1/access/tags" {
			continue
		}
		require.Less(t, index, firstApplicationCreate, "tag %d must be created before the application", index)
	}
}
