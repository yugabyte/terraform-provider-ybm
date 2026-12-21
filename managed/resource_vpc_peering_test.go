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
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	openapiclient "github.com/yugabyte/yugabytedb-managed-go-client-internal"
)

// These tests drive ybm_vpc_peering through the provider protocol, as Terraform does, against a
// fake of the YBM VPC peering API. They cover the create rows of the compatibility table in the
// functional spec, section 3.5.

const (
	testPeeringProjectID = "00000000-0000-0000-0000-0000000000a2"
	testPeeringResource  = "ybm_vpc_peering"
)

// fakePeeringAPI is a stateful stand-in for the YBM account and VPC peering routes.
type fakePeeringAPI struct {
	mu       sync.Mutex
	peerings map[string]*openapiclient.VpcPeeringData
	// requests holds the method and path of each request, and bodies the parsed body of each.
	requests []string
	bodies   []map[string]interface{}
	// omitCIDRs answers as an apiserver older than the cidrs field: with cidr only.
	omitCIDRs bool
}

func (f *fakePeeringAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	body, _ := io.ReadAll(r.Body)
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	var parsed map[string]interface{}
	if len(body) > 0 {
		_ = json.Unmarshal(body, &parsed)
	}
	f.bodies = append(f.bodies, parsed)

	if r.URL.Path == "/api/public/v1/account" {
		project := openapiclient.ProjectData{Spec: &openapiclient.ProjectDataSpec{Name: "default"}, Info: &openapiclient.ProjectDataInfo{Id: testPeeringProjectID}}
		account := openapiclient.AccountResponse{Data: openapiclient.AccountData{
			Spec: openapiclient.AccountSpec{Name: "test", AccountType: openapiclient.ACCOUNTTYPEENUM_YBDB},
			Info: openapiclient.AccountInfo{Id: testAccountID, Projects: &[]openapiclient.ProjectData{project}},
		}}
		f.write(w, http.StatusOK, account)
		return
	}
	prefix := "/api/public/v1/accounts/" + testAccountID + "/projects/" + testPeeringProjectID + "/vpc-peerings"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		f.write(w, http.StatusNotFound, map[string]interface{}{"error": map[string]interface{}{"detail": "no route " + r.URL.Path, "status": 404}})
		return
	}
	id := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, prefix), "/")
	switch {
	case id == "" && r.Method == http.MethodPost:
		var spec openapiclient.VpcPeeringSpec
		if err := json.Unmarshal(body, &spec); err != nil {
			f.write(w, http.StatusBadRequest, map[string]interface{}{"error": map[string]interface{}{"detail": err.Error(), "status": 400}})
			return
		}
		// As the API: cidrs wins, else cidr. cidr is the first CIDR.
		cidrs := spec.CustomerVpc.GetCidrs()
		if len(cidrs) == 0 && spec.CustomerVpc.GetCidr() != "" {
			cidrs = []string{spec.CustomerVpc.GetCidr()}
		}
		spec.CustomerVpc.SetCidrs(cidrs)
		if len(cidrs) > 0 {
			spec.CustomerVpc.SetCidr(cidrs[0])
		}
		peeringID := fmt.Sprintf("peering-%d", len(f.peerings)+1)
		f.peerings[peeringID] = &openapiclient.VpcPeeringData{Spec: spec, Info: openapiclient.VpcPeeringDataInfo{Id: peeringID, State: "ACTIVE"}}
		f.write(w, http.StatusAccepted, openapiclient.VpcPeeringResponse{Data: f.view(f.peerings[peeringID])})
	case id != "" && r.Method == http.MethodGet:
		p, ok := f.peerings[id]
		if !ok {
			f.write(w, http.StatusNotFound, map[string]interface{}{"error": map[string]interface{}{"detail": "VPC peering not found", "status": 404}})
			return
		}
		f.write(w, http.StatusOK, openapiclient.VpcPeeringResponse{Data: f.view(p)})
	case id != "" && r.Method == http.MethodDelete:
		delete(f.peerings, id)
		w.WriteHeader(http.StatusAccepted)
	default:
		f.write(w, http.StatusMethodNotAllowed, map[string]interface{}{"error": map[string]interface{}{"detail": "unexpected " + r.Method, "status": 405}})
	}
}

// view returns a peering as the API returns it.
func (f *fakePeeringAPI) view(p *openapiclient.VpcPeeringData) *openapiclient.VpcPeeringData {
	out := *p
	if f.omitCIDRs {
		out.Spec.CustomerVpc.Cidrs = nil
	}
	return &out
}

func (f *fakePeeringAPI) write(w http.ResponseWriter, status int, v interface{}) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// setCIDRs changes the CIDRs of a peering outside Terraform.
func (f *fakePeeringAPI) setCIDRs(id string, cidrs ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.peerings[id].Spec.CustomerVpc.SetCidrs(cidrs)
	f.peerings[id].Spec.CustomerVpc.SetCidr(cidrs[0])
}

// writes returns the requests that change a peering.
func (f *fakePeeringAPI) writes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.requests {
		if !strings.HasPrefix(r, http.MethodGet) {
			out = append(out, r)
		}
	}
	return out
}

// lastCreateBody returns the customer_vpc of the last create request.
func (f *fakePeeringAPI) lastCreateBody(t *testing.T) map[string]interface{} {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.requests) - 1; i >= 0; i-- {
		if strings.HasPrefix(f.requests[i], http.MethodPost) {
			return f.bodies[i]["customer_vpc"].(map[string]interface{})
		}
	}
	t.Fatal("no create request")
	return nil
}

func newPeeringHarness(t *testing.T) (*tfHarness, *fakePeeringAPI) {
	t.Helper()
	fake := &fakePeeringAPI{peerings: map[string]*openapiclient.VpcPeeringData{}}
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	u, _ := url.Parse(server.URL)

	srv := providerserver.NewProtocol6(New("test")())()
	ctx := context.Background()
	schemas, err := srv.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	providerType := schemas.Provider.ValueType()
	config := tfObject(t, providerType, map[string]interface{}{"auth_token": "token", "host": u.Host, "use_secure_host": false})
	resp, err := srv.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{Config: dynamic(t, providerType, config)})
	if err != nil || hasErrors(resp.Diagnostics) {
		t.Fatalf("configure: %v %v", err, resp.Diagnostics)
	}
	return &tfHarness{t: t, srv: srv, host: u.Host}, fake
}

// awsPeeringConfig returns the config of an AWS peering with the given application_vpc_info CIDR
// attributes, such as {"cidr": "10.0.0.0/16"} or {"cidrs": []string{...}}.
func awsPeeringConfig(cidrAttrs map[string]interface{}) map[string]interface{} {
	info := map[string]interface{}{
		"cloud":      "AWS",
		"account_id": "111122223333",
		"region":     "us-east-1",
		"vpc_id":     "vpc-0abc",
	}
	for k, v := range cidrAttrs {
		info[k] = v
	}
	return map[string]interface{}{
		"name":                 "app-peer",
		"yugabytedb_vpc_id":    "aeon-vpc",
		"application_vpc_info": info,
	}
}

// applicationVPCInfo returns the application_vpc_info of a state.
func applicationVPCInfo(t *testing.T, state tftypes.Value) map[string]tftypes.Value {
	t.Helper()
	var attrs, info map[string]tftypes.Value
	if err := state.As(&attrs); err != nil {
		t.Fatal(err)
	}
	if err := attrs["application_vpc_info"].As(&info); err != nil {
		t.Fatal(err)
	}
	return info
}

func stringOf(t *testing.T, v tftypes.Value) string {
	t.Helper()
	var s string
	if err := v.As(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func stringsOf(t *testing.T, v tftypes.Value) []string {
	t.Helper()
	if v.IsNull() {
		return nil
	}
	var elems []tftypes.Value
	if err := v.As(&elems); err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, e := range elems {
		out = append(out, stringOf(t, e))
	}
	return out
}

func requireCIDRs(t *testing.T, state tftypes.Value, cidr string, cidrs ...string) {
	t.Helper()
	info := applicationVPCInfo(t, state)
	if got := stringOf(t, info["cidr"]); got != cidr {
		t.Errorf("cidr is %q, want %q", got, cidr)
	}
	if got := stringsOf(t, info["cidrs"]); !equalStrings(got, cidrs) {
		t.Errorf("cidrs is %v, want %v", got, cidrs)
	}
}

// requireNoChange fails unless the plan of config against prior is no change.
func requireNoChange(t *testing.T, h *tfHarness, prior tftypes.Value, config map[string]interface{}) {
	t.Helper()
	p := h.plan(testPeeringResource, prior, config)
	if hasErrors(p.diags) {
		t.Fatalf("plan: %s", diagText(p.diags))
	}
	if p.requiresReplace {
		t.Fatalf("the plan replaces the peering")
	}
	if !p.planned.Equal(prior) {
		t.Fatalf("the plan changes the peering:\nprior   %v\nplanned %v", prior, p.planned)
	}
}

func createPeering(t *testing.T, h *tfHarness, config map[string]interface{}) tftypes.Value {
	t.Helper()
	state, diags := h.apply(testPeeringResource, tftypes.Value{}, config)
	if hasErrors(diags) {
		t.Fatalf("create: %s", diagText(diags))
	}
	return state
}

// New provider, config with cidr: works as before, with a deprecation warning.
func TestVPCPeeringCreateWithCIDR(t *testing.T) {
	h, fake := newPeeringHarness(t)
	config := awsPeeringConfig(map[string]interface{}{"cidr": "10.0.0.0/16"})

	typ := h.resourceType(testPeeringResource)
	validated, err := h.srv.ValidateResourceConfig(context.Background(), &tfprotov6.ValidateResourceConfigRequest{
		TypeName: testPeeringResource, Config: dynamic(t, typ, tfObject(t, typ, config)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diagText(validated.Diagnostics), "Use cidrs instead") {
		t.Errorf("no deprecation warning for cidr: %s", diagText(validated.Diagnostics))
	}

	state := createPeering(t, h, config)
	body := fake.lastCreateBody(t)
	if body["cidr"] != "10.0.0.0/16" || body["cidrs"] != nil {
		t.Errorf("the create request has cidr %v and cidrs %v, want cidr only", body["cidr"], body["cidrs"])
	}
	requireCIDRs(t, state, "10.0.0.0/16", "10.0.0.0/16")
	requireNoChange(t, h, h.read(testPeeringResource, state), config)
}

// New provider, config with cidrs: the request has the list, and Read sets cidr and cidrs.
func TestVPCPeeringCreateWithCIDRs(t *testing.T) {
	h, fake := newPeeringHarness(t)
	config := awsPeeringConfig(map[string]interface{}{"cidrs": []string{"10.0.0.0/16", "10.1.0.0/16"}})

	state := createPeering(t, h, config)
	body := fake.lastCreateBody(t)
	if fmt.Sprint(body["cidrs"]) != "[10.0.0.0/16 10.1.0.0/16]" || body["cidr"] != nil {
		t.Errorf("the create request has cidr %v and cidrs %v, want cidrs only", body["cidr"], body["cidrs"])
	}
	requireCIDRs(t, state, "10.0.0.0/16", "10.0.0.0/16", "10.1.0.0/16")
	requireNoChange(t, h, h.read(testPeeringResource, state), config)

	if diags := h.destroy(testPeeringResource, state); hasErrors(diags) {
		t.Fatalf("destroy: %s", diagText(diags))
	}
}

// New provider, a config that moves from cidr to cidrs with the same single CIDR: no change.
func TestVPCPeeringMoveFromCIDRToCIDRs(t *testing.T) {
	h, fake := newPeeringHarness(t)
	state := createPeering(t, h, awsPeeringConfig(map[string]interface{}{"cidr": "10.0.0.0/16"}))
	writes := len(fake.writes())

	requireNoChange(t, h, h.read(testPeeringResource, state), awsPeeringConfig(map[string]interface{}{"cidrs": []string{"10.0.0.0/16"}}))
	if len(fake.writes()) != writes {
		t.Errorf("the plan changed the peering: %v", fake.writes())
	}
}

// A state that an older provider wrote has no cidrs. Moving the config to cidrs = [cidr] without a
// refresh keeps the peering and only records cidrs in the state.
func TestVPCPeeringMoveToCIDRsFromOlderProviderState(t *testing.T) {
	h, fake := newPeeringHarness(t)
	state := createPeering(t, h, awsPeeringConfig(map[string]interface{}{"cidr": "10.0.0.0/16"}))
	old := withoutCIDRs(t, state)
	writes := len(fake.writes())
	config := awsPeeringConfig(map[string]interface{}{"cidrs": []string{"10.0.0.0/16"}})

	p := h.plan(testPeeringResource, old, config)
	if hasErrors(p.diags) || p.requiresReplace {
		t.Fatalf("plan: replace %v, %s", p.requiresReplace, diagText(p.diags))
	}
	if cidr := applicationVPCInfo(t, p.planned)["cidr"]; !cidr.IsKnown() || stringOf(t, cidr) != "10.0.0.0/16" {
		t.Errorf("cidr is planned as %v, want it to stay 10.0.0.0/16", cidr)
	}

	updated, diags := h.apply(testPeeringResource, old, config)
	if hasErrors(diags) {
		t.Fatalf("apply: %s", diagText(diags))
	}
	requireCIDRs(t, updated, "10.0.0.0/16", "10.0.0.0/16")
	if len(fake.writes()) != writes {
		t.Errorf("the update changed the peering: %v", fake.writes()[writes:])
	}

	// The config that the older provider used plans no change against its own state either.
	requireNoChange(t, h, old, awsPeeringConfig(map[string]interface{}{"cidr": "10.0.0.0/16"}))
}

// withoutCIDRs returns the state with application_vpc_info.cidrs null, as an older provider wrote it.
func withoutCIDRs(t *testing.T, state tftypes.Value) tftypes.Value {
	t.Helper()
	out, err := tftypes.Transform(state, func(p *tftypes.AttributePath, v tftypes.Value) (tftypes.Value, error) {
		if p.Equal(tftypes.NewAttributePath().WithAttributeName("application_vpc_info").WithAttributeName("cidrs")) {
			return tftypes.NewValue(v.Type(), nil), nil
		}
		return v, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A config with cidr plans no change after CIDRs are added outside Terraform. cidr stays the first
// CIDR, and cidrs shows all of them.
func TestVPCPeeringCIDRsAddedOutsideTerraform(t *testing.T) {
	h, fake := newPeeringHarness(t)
	config := awsPeeringConfig(map[string]interface{}{"cidr": "10.0.0.0/16"})
	state := createPeering(t, h, config)

	fake.setCIDRs("peering-1", "10.0.0.0/16", "10.1.0.0/16")
	refreshed := h.read(testPeeringResource, state)
	requireCIDRs(t, refreshed, "10.0.0.0/16", "10.0.0.0/16", "10.1.0.0/16")
	requireNoChange(t, h, refreshed, config)
}

// A change to cidrs replaces the peering, until the provider can edit its CIDRs.
func TestVPCPeeringCIDRsChangeReplaces(t *testing.T) {
	h, _ := newPeeringHarness(t)
	state := createPeering(t, h, awsPeeringConfig(map[string]interface{}{"cidrs": []string{"10.0.0.0/16"}}))

	for name, cidrs := range map[string][]string{
		"added":     {"10.0.0.0/16", "10.1.0.0/16"},
		"replaced":  {"10.2.0.0/16"},
		"reordered": {"10.1.0.0/16", "10.0.0.0/16"},
	} {
		t.Run(name, func(t *testing.T) {
			prior := state
			if name == "reordered" {
				prior = createPeering(t, h, awsPeeringConfig(map[string]interface{}{"cidrs": []string{"10.0.0.0/16", "10.1.0.0/16"}}))
			}
			p := h.with(t).plan(testPeeringResource, prior, awsPeeringConfig(map[string]interface{}{"cidrs": cidrs}))
			if hasErrors(p.diags) {
				t.Fatalf("plan: %s", diagText(p.diags))
			}
			if !p.requiresReplace {
				t.Errorf("the plan does not replace the peering")
			}
			if got := stringOf(t, applicationVPCInfo(t, p.planned)["cidr"]); got != cidrs[0] {
				t.Errorf("cidr is planned as %q, want %q", got, cidrs[0])
			}
		})
	}

	// A change to the deprecated cidr still replaces the peering too.
	p := h.plan(testPeeringResource, createPeering(t, h, awsPeeringConfig(map[string]interface{}{"cidr": "10.0.0.0/16"})),
		awsPeeringConfig(map[string]interface{}{"cidr": "10.2.0.0/16"}))
	if hasErrors(p.diags) || !p.requiresReplace {
		t.Errorf("a change to cidr: replace %v, %s", p.requiresReplace, diagText(p.diags))
	}
}

func TestVPCPeeringCIDRConfigErrors(t *testing.T) {
	h, _ := newPeeringHarness(t)
	for name, tc := range map[string]struct {
		attrs map[string]interface{}
		want  string
	}{
		"cidr and cidrs": {map[string]interface{}{"cidr": "10.0.0.0/16", "cidrs": []string{"10.0.0.0/16"}}, "cidrs"},
		"empty cidrs":    {map[string]interface{}{"cidrs": []string{}}, "at least 1"},
		"duplicate":      {map[string]interface{}{"cidrs": []string{"10.0.0.0/16", "10.0.0.0/16"}}, "duplicate"},
		"no CIDR on AWS": {map[string]interface{}{}, "No Application VPC CIDR specified"},
	} {
		t.Run(name, func(t *testing.T) {
			_, diags := h.with(t).apply(testPeeringResource, tftypes.Value{}, awsPeeringConfig(tc.attrs))
			if !hasErrors(diags) || !strings.Contains(diagText(diags), tc.want) {
				t.Errorf("got %s, want an error with %q", diagText(diags), tc.want)
			}
		})
	}
}

// An apiserver older than the cidrs field returns only cidr. Read sets cidrs to it.
func TestVPCPeeringReadFromOlderAPI(t *testing.T) {
	h, fake := newPeeringHarness(t)
	fake.omitCIDRs = true
	config := awsPeeringConfig(map[string]interface{}{"cidr": "10.0.0.0/16"})
	state := createPeering(t, h, config)
	requireCIDRs(t, state, "10.0.0.0/16", "10.0.0.0/16")
	requireNoChange(t, h, h.read(testPeeringResource, state), config)
}
