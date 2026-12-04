package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
}

func (s *accessAPIServer) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen...)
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
