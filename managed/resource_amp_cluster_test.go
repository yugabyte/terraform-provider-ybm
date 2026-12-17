/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	openapiclient "github.com/yugabyte/yugabytedb-managed-go-client-internal"
)

const testAccountID = "6c1f3c2e-1d2a-4f7b-9a0e-1b2c3d4e5f60"

func newTestYcpClient(t *testing.T, handler http.HandlerFunc) *openapiclient.APIClient {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	u, _ := url.Parse(server.URL)
	cfg := openapiclient.NewConfiguration()
	cfg.Host = u.Host
	cfg.Scheme = "http"
	cfg.UserAgent = "terraform-provider-ybm/test"
	client := openapiclient.NewAPIClient(cfg)
	client.GetConfig().AddDefaultHeader("Authorization", "Bearer token")
	return client
}

func TestYcpDoSendsAuthenticatedRequestAndUnwrapsData(t *testing.T) {
	var gotPath, gotQuery, gotAuth, gotAgent, gotMethod string
	var gotBody map[string]interface{}
	client := newTestYcpClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery, gotMethod = r.URL.Path, r.URL.RawQuery, r.Method
		gotAuth, gotAgent = r.Header.Get("Authorization"), r.Header.Get("User-Agent")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.Write([]byte(`{"data":{"environments":[]}}`))
	})

	data, err := ycpDo(context.Background(), client, http.MethodPost, testAccountID, "/clusters",
		url.Values{"kind": {"cluster"}}, map[string]string{"k": "v"})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/public/v1/accounts/"+testAccountID+"/ycp/clusters" {
		t.Errorf("path = %s", gotPath)
	}
	if gotMethod != http.MethodPost || gotQuery != "kind=cluster" {
		t.Errorf("method/query = %s %s", gotMethod, gotQuery)
	}
	if gotAuth != "Bearer token" || gotAgent != "terraform-provider-ybm/test" {
		t.Errorf("headers = %q %q", gotAuth, gotAgent)
	}
	if gotBody["k"] != "v" {
		t.Errorf("body = %v", gotBody)
	}
	if string(data) != `{"environments":[]}` {
		t.Errorf("data = %s", data)
	}
}

func TestYcpDoReportsApiErrorDetail(t *testing.T) {
	client := newTestYcpClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":{"status":404,"detail":"Environment not found"}}`))
	})
	_, err := ycpDo(context.Background(), client, http.MethodGet, testAccountID, "/environments/x", nil, nil)
	if !isYcpNotFound(err) || !strings.Contains(err.Error(), "Environment not found") {
		t.Fatalf("err = %v", err)
	}
}

func TestYcpDoAcceptsEmptyBody(t *testing.T) {
	client := newTestYcpClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	data, err := ycpDo(context.Background(), client, http.MethodPost, testAccountID, "/environments/x/desired", nil, map[string]int{})
	if err != nil || data != nil {
		t.Fatalf("data = %s, err = %v", data, err)
	}
}

func TestAmpDefaultMemory(t *testing.T) {
	for cpu, want := range map[string]string{"2": "16384Mi", "0.5": "4096Mi", "500m": "4096Mi", "4": "32768Mi"} {
		got, err := ampDefaultMemory(cpu)
		if err != nil || got != want {
			t.Errorf("ampDefaultMemory(%q) = %q, %v; want %q", cpu, got, err, want)
		}
	}
	for _, cpu := range []string{"", "two", "-1", "xm"} {
		if _, err := ampDefaultMemory(cpu); err == nil {
			t.Errorf("ampDefaultMemory(%q) succeeded", cpu)
		}
	}
}

func TestAmpEndpointSpecLeavesUnsetValuesToTheService(t *testing.T) {
	nullMap := types.MapNull(types.StringType)
	plan := AmpEndpoint{Credentials: &AmpCredentials{Password: types.StringValue("S3cretPassw0rd")}, Cpu: types.StringUnknown(),
		Memory: types.StringUnknown(), ConnectivityMode: types.StringUnknown(), PgSettings: nullMap}
	c, err := newAmpEndpointConfig(ampRoleReadWrite, plan, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(c.spec(true))
	if string(b) != `{"role":"read_write","password":"S3cretPassw0rd"}` {
		t.Errorf("create spec = %s", b)
	}

	// On an update, a new cpu brings memory with it, and unmanaged collections are left out.
	prior := plan
	prior.Cpu, prior.Memory = types.StringValue("2"), types.StringValue("16Gi")
	plan.Cpu, plan.ConnectivityMode = types.StringValue("4"), types.StringValue("cluster_ip")
	c, err = newAmpEndpointConfig(ampRoleReadWrite, plan, &prior)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(c.spec(false)); string(b) != `{"resources":{"cpu":"4","memory":"32768Mi"}}` {
		t.Errorf("update spec = %s", b)
	}

	// Removing managed collections from the configuration clears them, with the mode connectivity
	// already has.
	prior.AllowedCidrs = []types.String{types.StringValue("10.0.0.0/8")}
	prior.PgSettings = types.MapValueMust(types.StringType, map[string]attr.Value{"work_mem": types.StringValue("64MB")})
	c, _ = newAmpEndpointConfig(ampRoleReadWrite, plan, &prior)
	if b, _ := json.Marshal(c.spec(false)); !strings.Contains(string(b), `"connectivity":{"mode":"cluster_ip","allowed_cidrs":[]},"pg_settings":{}`) {
		t.Errorf("update spec = %s", b)
	}
}

func TestAmpClusterConfigLeavesUnsetValuesToTheService(t *testing.T) {
	nullMap := types.MapNull(types.StringType)
	noMain := types.ObjectNull(ampMainBranchAttrTypes)
	c := newAmpClusterConfig(types.Int64Unknown(), types.StringUnknown(), noMain, noMain)
	if b, _ := json.Marshal(c.clusterSpec()); string(b) != `{}` {
		t.Errorf("cluster spec = %s", b)
	}
	if b, _ := json.Marshal(c.mainBranchSpec(true)); string(b) != `{}` {
		t.Errorf("main branch spec = %s", b)
	}
	main := AmpMainBranch{PgSettings: nullMap, Extensions: []types.String{types.StringValue("vector")}, ID: types.StringNull(), State: types.StringNull()}.object()
	c = newAmpClusterConfig(types.Int64Value(17), types.StringValue("postgres"), main, noMain)
	// The main branch gets its extensions from the spec its cluster is created with. More are
	// declared on the branch itself, once it exists.
	if b, _ := json.Marshal(c.clusterSpec()); string(b) != `{"pg_version":17,"engine":"postgres","extensions":["vector"]}` {
		t.Errorf("cluster spec = %s", b)
	}
	if b, _ := json.Marshal(c.mainBranchSpec(false)); string(b) != `{}` {
		t.Errorf("a new main branch got extensions: %s", b)
	}
	if b, _ := json.Marshal(c.mainBranchSpec(true)); string(b) != `{"extensions":["vector"]}` {
		t.Errorf("main branch spec = %s", b)
	}
}

func endpointObserved(state, address, applied string) ampObserved {
	attrs := map[string]string{"address": address}
	if applied != "" {
		attrs["applied_generation"] = applied
	}
	return ampObserved{Kind: ampKindEndpoint, ID: "endpoint/" + "p/c/main/primary", State: state, Attrs: attrs}
}

func TestAmpResourceProgress(t *testing.T) {
	endpoint := "p/c/main/primary"
	desired := []ampResource{
		{Kind: ampKindEndpoint, Name: endpoint, Generation: 2},
		{Kind: ampKindBranch, Name: "p/c/dev", Generation: 3},
		{Kind: ampKindBranch, Name: "p/c/new"},
	}
	cases := []struct {
		name     string
		kind     string
		path     string
		observed []ampObserved
		done     bool
		failed   bool
	}{
		{"not observed", ampKindEndpoint, endpoint, nil, false, false},
		{"provisioning", ampKindEndpoint, endpoint, []ampObserved{endpointObserved("provisioning", "", "")}, false, false},
		{"ready without address", ampKindEndpoint, endpoint, []ampObserved{endpointObserved("ready", "", "2")}, false, false},
		{"stale generation", ampKindEndpoint, endpoint, []ampObserved{endpointObserved("ready", "h:5432", "1")}, false, false},
		{"converged", ampKindEndpoint, endpoint, []ampObserved{endpointObserved("ready", "h:5432", "2")}, true, false},
		// Still ready from its creation, before the agent has applied its first change.
		{"first change not applied yet", ampKindEndpoint, endpoint, []ampObserved{endpointObserved("ready", "h:5432", "")}, false, false},
		{"rejected endpoint", ampKindEndpoint, endpoint, []ampObserved{endpointObserved("rejected", "", "")}, false, true},
		{"cluster drift", ampKindCluster, "p/c", []ampObserved{{Kind: ampKindCluster, ID: "cluster/p/c", State: "drift"}}, false, true},
		{"branch needs no address", ampKindBranch, "p/c/dev", []ampObserved{{Kind: ampKindBranch, ID: "branch/p/c/dev", State: "ready", Attrs: map[string]string{"applied_generation": "3"}}}, true, false},
		{"branch stale", ampKindBranch, "p/c/dev", []ampObserved{{Kind: ampKindBranch, ID: "branch/p/c/dev", State: "ready", Attrs: map[string]string{"applied_generation": "2"}}}, false, false},
		{"branch first change not applied yet", ampKindBranch, "p/c/dev", []ampObserved{{Kind: ampKindBranch, ID: "branch/p/c/dev", State: "ready"}}, false, false},
		// A new resource is at generation 0, with no applied_generation until its first change.
		{"new branch", ampKindBranch, "p/c/new", []ampObserved{{Kind: ampKindBranch, ID: "branch/p/c/new", State: "ready"}}, true, false},
	}
	for _, tc := range cases {
		done, waitingOn, err := ampResourceProgress(desired, tc.observed, tc.kind, tc.path)
		if done != tc.done || (err != nil) != tc.failed {
			t.Errorf("%s: done = %v, err = %v", tc.name, done, err)
		}
		if !done && err == nil && waitingOn == "" {
			t.Errorf("%s: no reason given for waiting", tc.name)
		}
	}
}

func TestReadAmpCluster(t *testing.T) {
	// The main branch has the extensions its cluster was created with, those declared on it, and
	// those the agent reports for it, such as its engine's.
	desired := []ampResource{
		{Kind: ampKindCluster, Name: "p/c", Spec: json.RawMessage(`{"extensions":["vector"]}`)},
		{Kind: ampKindBranch, Name: "p/c/main", Spec: json.RawMessage(`{"pg_settings":{"work_mem":"32MB","jit":"off"},"extensions":["vector","postgis"]}`)},
	}
	observed := []ampObserved{
		{Kind: ampKindCluster, ID: "cluster/p/c", State: "ready", Attrs: map[string]string{"id": "amp-uuid", "pg_version": "18", "engine": "postgres"}},
		{Kind: ampKindBranch, ID: "branch/p/c/main", State: "ready", Attrs: map[string]string{"id": "main-uuid", "extensions": "age,vector"}},
		{Kind: ampKindBranch, ID: "branch/p/c/dev", State: "provisioning", Attrs: map[string]string{"id": "dev-uuid"}},
	}
	s, found, err := readAmpCluster(desired, observed, "p", "c")
	if err != nil || !found {
		t.Fatalf("found = %v, err = %v", found, err)
	}
	// What the spec leaves out is read from what AMP applied.
	want := ampClusterStatus{
		Config: ampClusterConfig{PgVersion: 18, Engine: "postgres",
			BranchPgSettings: &map[string]string{"work_mem": "32MB", "jit": "off"}, BranchExtensions: []string{"age", "postgis", "vector"}},
		ClusterID:   "amp-uuid",
		State:       "ready",
		BranchID:    "main-uuid",
		BranchState: "ready",
	}
	if !reflect.DeepEqual(s, want) {
		t.Errorf("status = %+v", s)
	}
	// Before the agent reports it, they are those the cluster was created with.
	seeded := []ampResource{desired[0], {Kind: ampKindBranch, Name: "p/c/main", Spec: json.RawMessage(`{"pg_settings":{"jit":"off"}}`)}}
	if s, _, _ := readAmpCluster(seeded, observed[:1], "p", "c"); fmt.Sprint(s.Config.BranchExtensions) != "[vector]" {
		t.Errorf("extensions of a main branch that declares none = %v", s.Config.BranchExtensions)
	}
	// Until the agent reports the main branch, it has no ID.
	s, _, _ = readAmpCluster(desired, observed[:1], "p", "c")
	if s.BranchID != "" || s.BranchState != "creating" {
		t.Errorf("unreported main branch: id = %q, state = %q", s.BranchID, s.BranchState)
	}
	if _, found, _ := readAmpCluster(desired, observed, "p", "other"); found {
		t.Error("found a cluster that is not declared")
	}
}

// replacingAttributes returns the top-level attributes of a resource whose plan modifiers turn a
// change of them into a replacement of the resource. Every kind of attribute keeps its plan
// modifiers in a PlanModifiers field, which is read by reflection so that no kind is left out. A
// replacement a resource asks for in its own ModifyPlan is not seen here; none of these does.
func replacingAttributes(t *testing.T, r resource.Resource) map[string]bool {
	ctx := context.Background()
	var resp resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &resp)
	replacing := map[string]bool{}
	for name, a := range resp.Schema.Attributes {
		modifiers := reflect.ValueOf(a).FieldByName("PlanModifiers")
		if !modifiers.IsValid() {
			t.Errorf("%s: its plan modifiers cannot be read from a %T", name, a)
			continue
		}
		for i := 0; i < modifiers.Len(); i++ {
			m, ok := modifiers.Index(i).Interface().(interface{ Description(context.Context) string })
			if !ok {
				t.Errorf("%s: a plan modifier of a %T has no description", name, a)
				continue
			}
			if strings.Contains(m.Description(ctx), "destroy and recreate") {
				replacing[name] = true
			}
		}
	}
	return replacing
}

// The provider keeps its own lists of the attributes whose change replaces a resource: to refuse
// such an edit of a cluster or a branch, and to check the password of an endpoint that is
// replaced. Each must name every such attribute of its resource, and no other.
func TestAmpReplacingAttributesMatchTheSchemas(t *testing.T) {
	for _, tc := range []struct {
		name     string
		resource resource.Resource
		listed   []string
	}{
		{"ybm_amp_cluster", &resourceAmpCluster{}, append(ampClusterFixedAttributes(), "region")},
		{"ybm_amp_byoc_cluster", &resourceByocCluster{}, append(ampClusterFixedAttributes(), "environment_id", "storage_pool")},
		{"ybm_amp_branch", &resourceAmpBranch{}, ampBranchFixedAttributes},
		{"ybm_amp_endpoint", &resourceAmpEndpoint{}, ampEndpointReplaceAttributes},
	} {
		listed := map[string]bool{}
		for _, name := range tc.listed {
			listed[name] = true
		}
		if replacing := replacingAttributes(t, tc.resource); !reflect.DeepEqual(replacing, listed) {
			t.Errorf("%s: a change replaces it for %v, the provider lists %v", tc.name, replacing, listed)
		}
	}
}

// AMP parses each allowed CIDR with net.ParseCIDR and refuses what does not parse, so the same
// parse is made at plan time, on the value as written: one with spaces around it, or an empty
// one, is refused here though AMP would trim or skip it.
func TestAmpCIDRValidator(t *testing.T) {
	for value, wantError := range map[string]string{
		"10.0.0.0/16":     "",
		"49.36.48.170/32": "",
		"10.0.0.5/8":      "", // host bits set: AMP accepts it
		"2001:db8::/32":   "",
		// A bare address is told the prefix length it needs. One written in IPv6 form is 128 bits
		// wide even when it holds an IPv4 address, where /32 would be a block of every such address.
		"49.36.48.170":        `"49.36.48.170" is not a valid CIDR block. A prefix length is required, such as 49.36.48.170/32.`,
		"2001:db8::1":         `"2001:db8::1" is not a valid CIDR block. A prefix length is required, such as 2001:db8::1/128.`,
		"::ffff:49.36.48.170": `"::ffff:49.36.48.170" is not a valid CIDR block. A prefix length is required, such as ::ffff:49.36.48.170/128.`,
		// Anything else that does not parse is not told that it lacks a prefix length.
		"10.0.0.0/33": `"10.0.0.0/33" is not a valid CIDR block. A valid one looks like 203.0.113.0/24.`,
		"office":      `"office" is not a valid CIDR block. A valid one looks like 203.0.113.0/24.`,
		"":            `"" is not a valid CIDR block. A valid one looks like 203.0.113.0/24.`,
		" office ":    `" office " is not a valid CIDR block. A valid one looks like 203.0.113.0/24.`,
		// A block that is valid but for the spaces around it is told only that.
		" 10.0.0.0/16": `" 10.0.0.0/16" is not a valid CIDR block. Remove the spaces around it.`,
		"10.0.0.0/16 ": `"10.0.0.0/16 " is not a valid CIDR block. Remove the spaces around it.`,
	} {
		var resp validator.StringResponse
		ampCIDRValidator{}.ValidateString(context.Background(), validator.StringRequest{ConfigValue: types.StringValue(value)}, &resp)
		got := ""
		if resp.Diagnostics.HasError() {
			got = resp.Diagnostics.Errors()[0].Detail()
		}
		if got != wantError {
			t.Errorf("%q: error = %q, want %q", value, got, wantError)
		}
	}
	// A value that is not known yet, as from another resource, is checked once it is.
	for _, value := range []types.String{types.StringNull(), types.StringUnknown()} {
		var resp validator.StringResponse
		ampCIDRValidator{}.ValidateString(context.Background(), validator.StringRequest{ConfigValue: value}, &resp)
		if resp.Diagnostics.HasError() {
			t.Errorf("%v was refused: %v", value, resp.Diagnostics)
		}
	}
}

// A refusal ends when the resource reads anything but the refusal or a retry in progress. Another
// refusal after that starts the clock again, rather than counting from the first.
func TestAmpRetryClock(t *testing.T) {
	ampRetryLimit = 50 * time.Millisecond
	t.Cleanup(func() { ampRetryLimit = 10 * time.Minute })
	refused := ampObserved{Kind: ampKindBranch, ID: "branch/p/c/dev", State: ampStateError, Error: "HTTP 503: busy (service_unavailable)"}
	retrying := ampObserved{Kind: ampKindBranch, ID: "branch/p/c/dev", State: "creating"}
	ready := ampObserved{Kind: ampKindBranch, ID: "branch/p/c/dev", State: ampStateReady}
	clock := ampRetryClock{}
	if err := clock.check(refused); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	// A retry in progress does not end the refusal.
	if err := clock.check(retrying); err != nil {
		t.Fatal(err)
	}
	if err := clock.check(refused); err == nil || !strings.Contains(err.Error(), "branch p/c/dev is still refused after being retried") {
		t.Fatalf("err = %v", err)
	}
	// Converging does.
	if err := clock.check(ready); err != nil {
		t.Fatal(err)
	}
	if err := clock.check(refused); err != nil {
		t.Errorf("a new refusal counted from the first: %v", err)
	}
	// An error that is not retried is not timed here.
	if err := clock.check(ampObserved{ID: "branch/p/c/dev", State: ampStateError, Error: "HTTP 400: no"}); err != nil {
		t.Fatal(err)
	}
}

func TestReadAmpEndpoint(t *testing.T) {
	desired := []ampResource{{Kind: ampKindEndpoint, Name: "p/c/main/primary", Spec: json.RawMessage(
		`{"role":"read_write","password":"pw123456","connectivity":{"allowed_cidrs":["10.0.0.0/16"]},"pg_settings":{"work_mem":"64MB"}}`)}}
	observed := []ampObserved{{Kind: ampKindEndpoint, ID: "endpoint/p/c/main/primary", State: "ready", Attrs: map[string]string{
		"id": "ep-uuid", "address": "db.example.com:5432", "tls_ca_crt": "CA", "cpu": "2", "memory": "16Gi", "connectivity_mode": "cluster_ip"}}}
	s, found, err := readAmpEndpoint(desired, observed, "p/c/main/primary")
	if err != nil || !found {
		t.Fatalf("found = %v, err = %v", found, err)
	}
	want := ampEndpointStatus{
		Config: ampEndpointConfig{Role: "read_write", Cpu: "2", Memory: "16Gi", ConnectivityMode: "cluster_ip",
			AllowedCidrs: &[]string{"10.0.0.0/16"}, PgSettings: &map[string]string{"work_mem": "64MB"}},
		EndpointID: "ep-uuid", State: "ready", Host: "db.example.com", Port: "5432", TlsCaCertificate: "CA",
	}
	if !reflect.DeepEqual(s, want) {
		t.Errorf("status = %+v", s)
	}
}

func TestCollectionsReadBackOnlyWhenManaged(t *testing.T) {
	nullMap := types.MapNull(types.StringType)
	emptyMap := types.MapValueMust(types.StringType, map[string]attr.Value{})
	if got := mapToTf(nil, emptyMap); got.IsNull() || len(got.Elements()) != 0 {
		t.Errorf("an empty map read back as %v", got)
	}
	// Settings Terraform does not manage, such as those a fork inherits, stay out of state.
	if got := mapToTf(map[string]string{"a": "b"}, nullMap); !got.IsNull() {
		t.Errorf("an unmanaged map read back as %v", got)
	}
	if got := stringsToTf(nil, []types.String{}); got == nil || len(got) != 0 {
		t.Errorf("an empty set read back as %v", got)
	}
	if got := stringsToTf([]string{"a"}, nil); got != nil {
		t.Errorf("an unmanaged set read back as %v", got)
	}
	if got := managedMap(nullMap, nullMap); got != nil {
		t.Errorf("an unmanaged map is sent as %v", *got)
	}
	if got := managedMap(nullMap, emptyMap); got == nil || len(*got) != 0 {
		t.Errorf("a removed map is sent as %v", got)
	}
}

func TestByocEnvironmentID(t *testing.T) {
	for name, want := range map[string]string{"acme-prod": "acme-prod", " Acme Prod ": "acme-prod", "acme_prod/eu": "acme-prod-eu"} {
		if got := byocEnvironmentID(name); got != want {
			t.Errorf("byocEnvironmentID(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestIsYcpTransient(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&ycpError{StatusCode: 500}, true},
		{&ycpError{StatusCode: 503}, true},
		{&ycpError{StatusCode: 429}, true},
		{&ycpError{StatusCode: 401}, false},
		{&ycpError{StatusCode: 403}, false},
		{&ycpError{StatusCode: 404}, false},
		{&url.Error{Op: "Get", URL: "http://x", Err: io.EOF}, true},
		{fmt.Errorf("unable to parse the cluster list: bad json"), false},
	} {
		if got := isYcpTransient(tc.err); got != tc.want {
			t.Errorf("isYcpTransient(%v) = %v", tc.err, got)
		}
	}
}

func TestWaitForAmpFailsFastOnAPermanentError(t *testing.T) {
	ampPollInterval = time.Millisecond
	t.Cleanup(func() { ampPollInterval = 10 * time.Second })
	calls := 0
	client := newTestYcpClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"error":{"status":403,"detail":"Forbidden"}}`))
	})
	err := waitForAmp(context.Background(), newAmpScope(client, testAccountID, "", ""), ampClusterTargets(testAccountID, "c"))
	if err == nil || !strings.Contains(err.Error(), "Forbidden") || calls != 1 {
		t.Errorf("calls = %d, err = %v", calls, err)
	}
}

func TestWaitForAmpReportsWhatItWaitedOn(t *testing.T) {
	ampPollInterval = time.Millisecond
	ampOperationTimeout = 20 * time.Millisecond
	t.Cleanup(func() { ampPollInterval, ampOperationTimeout = 10*time.Second, 60*time.Minute })
	fake := newFakeYcp()
	fake.addByocEnv("env", "READY")
	fake.addByocPool("env", "p")
	fake.byoc["env"].desired = append(fake.byoc["env"].desired, ampResource{Kind: ampKindCluster, Name: "p/c"})
	client := newTestYcpClient(t, func(w http.ResponseWriter, r *http.Request) {
		// The agent never reports anything.
		if strings.HasSuffix(r.URL.Path, "/environments/env") {
			w.Write([]byte(`{"data":{"id":"env","state":"READY","resources":[]}}`))
			return
		}
		fake.ServeHTTP(w, r)
	})
	err := waitForAmp(context.Background(), newAmpScope(client, testAccountID, "env", "p"), []ampTarget{{Kind: ampKindCluster, Name: "p/c"}})
	if err == nil || !strings.Contains(err.Error(), "timed out") || !strings.Contains(err.Error(), "cluster p/c has not been reported yet") {
		t.Errorf("err = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = waitForAmp(ctx, newAmpScope(client, testAccountID, "env", "p"), []ampTarget{{Kind: ampKindCluster, Name: "p/c"}})
	if err == nil || strings.Contains(err.Error(), "timed out") {
		t.Errorf("a cancelled wait reported %v", err)
	}
}
