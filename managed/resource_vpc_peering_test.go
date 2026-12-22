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
	"slices"
	"strings"
	"sync"
	"testing"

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
	// requests holds the method and path of each request.
	requests []string
	// lastCreate is the customer_vpc of the last create request.
	lastCreate map[string]interface{}
	// omitCIDRs answers as an apiserver older than the cidrs field: with cidr only.
	omitCIDRs bool
}

func (f *fakePeeringAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	body, _ := io.ReadAll(r.Body)
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)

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
		var parsed map[string]interface{}
		var spec openapiclient.VpcPeeringSpec
		if err := json.Unmarshal(body, &parsed); err == nil {
			err = json.Unmarshal(body, &spec)
		}
		if parsed == nil {
			f.write(w, http.StatusBadRequest, map[string]interface{}{"error": map[string]interface{}{"detail": "bad body", "status": 400}})
			return
		}
		f.lastCreate, _ = parsed["customer_vpc"].(map[string]interface{})
		// As the API: cidrs wins, else cidr. cidr is the first CIDR, in the order sent.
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

func newPeeringHarness(t *testing.T) (*tfHarness, *fakePeeringAPI) {
	t.Helper()
	fake := &fakePeeringAPI{peerings: map[string]*openapiclient.VpcPeeringData{}}
	return newTfHarnessFor(t, fake), fake
}

// awsPeeringConfig returns the config of an AWS peering with the given application_vpc_info
// attributes, such as {"cidr": "10.0.0.0/16"} or {"cidrs": []string{...}}.
func awsPeeringConfig(infoAttrs map[string]interface{}) map[string]interface{} {
	info := map[string]interface{}{
		"cloud":      "AWS",
		"account_id": "111122223333",
		"region":     "us-east-1",
		"vpc_id":     "vpc-0abc",
	}
	for k, v := range infoAttrs {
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

// stringsOf returns the strings of a set, sorted.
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
	slices.Sort(out)
	return out
}

// requireCIDRs checks cidr and cidrs of a state. cidrs is compared as a set.
func requireCIDRs(t *testing.T, state tftypes.Value, cidr string, cidrs ...string) {
	t.Helper()
	info := applicationVPCInfo(t, state)
	if got := stringOf(t, info["cidr"]); got != cidr {
		t.Errorf("cidr is %q, want %q", got, cidr)
	}
	want := slices.Sorted(slices.Values(cidrs))
	if got := stringsOf(t, info["cidrs"]); !slices.Equal(got, want) {
		t.Errorf("cidrs is %v, want %v", got, want)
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

// A create sends what the config has, and a refresh then plans no change. cidr is the first CIDR
// the API returns, and the provider sends cidrs sorted.
func TestVPCPeeringCreate(t *testing.T) {
	for name, tc := range map[string]struct {
		attrs map[string]interface{}
		// omitCIDRs answers as an apiserver older than the cidrs field.
		omitCIDRs bool
		// The request has wantCIDR as cidr, or wantSent as cidrs.
		wantCIDR  string
		wantSent  []string
		wantState []string
	}{
		"cidr": {
			attrs:     map[string]interface{}{"cidr": "10.0.0.0/16"},
			wantCIDR:  "10.0.0.0/16",
			wantState: []string{"10.0.0.0/16"},
		},
		"cidrs": {
			attrs:     map[string]interface{}{"cidrs": []string{"10.1.0.0/16", "10.0.0.0/16"}},
			wantSent:  []string{"10.0.0.0/16", "10.1.0.0/16"},
			wantState: []string{"10.0.0.0/16", "10.1.0.0/16"},
		},
		"older API": {
			attrs:     map[string]interface{}{"cidr": "10.0.0.0/16"},
			omitCIDRs: true,
			wantCIDR:  "10.0.0.0/16",
			wantState: []string{"10.0.0.0/16"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, fake := newPeeringHarness(t)
			fake.omitCIDRs = tc.omitCIDRs
			config := awsPeeringConfig(tc.attrs)

			state := createPeering(t, h, config)
			body := fake.lastCreate
			if tc.wantCIDR != "" && (body["cidr"] != tc.wantCIDR || body["cidrs"] != nil) {
				t.Errorf("the create request has cidr %v and cidrs %v, want cidr %s only", body["cidr"], body["cidrs"], tc.wantCIDR)
			}
			if tc.wantSent != nil && (fmt.Sprint(body["cidrs"]) != fmt.Sprint(tc.wantSent) || body["cidr"] != nil) {
				t.Errorf("the create request has cidr %v and cidrs %v, want cidrs %v only", body["cidr"], body["cidrs"], tc.wantSent)
			}
			requireCIDRs(t, state, tc.wantState[0], tc.wantState...)
			requireNoChange(t, h, h.read(testPeeringResource, state), config)

			if diags := h.destroy(testPeeringResource, state); hasErrors(diags) {
				t.Fatalf("destroy: %s", diagText(diags))
			}
		})
	}
}

// The deprecated cidr still works, with a warning.
func TestVPCPeeringCIDRDeprecationWarning(t *testing.T) {
	h, _ := newPeeringHarness(t)
	typ := h.resourceType(testPeeringResource)
	validated, err := h.srv.ValidateResourceConfig(context.Background(), &tfprotov6.ValidateResourceConfigRequest{
		TypeName: testPeeringResource, Config: dynamic(t, typ, tfObject(t, typ, awsPeeringConfig(map[string]interface{}{"cidr": "10.0.0.0/16"}))),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diagText(validated.Diagnostics), "Use cidrs instead") {
		t.Errorf("no deprecation warning for cidr: %s", diagText(validated.Diagnostics))
	}
}

// A config that moves from cidr to cidrs with the same single CIDR keeps the peering, whether the
// state was refreshed by this provider or written by an older one, which has no cidrs.
func TestVPCPeeringMoveFromCIDRToCIDRs(t *testing.T) {
	cidrConfig := awsPeeringConfig(map[string]interface{}{"cidr": "10.0.0.0/16"})
	cidrsConfig := awsPeeringConfig(map[string]interface{}{"cidrs": []string{"10.0.0.0/16"}})

	t.Run("refreshed state", func(t *testing.T) {
		h, fake := newPeeringHarness(t)
		state := h.read(testPeeringResource, createPeering(t, h, cidrConfig))
		writes := len(fake.writes())

		requireNoChange(t, h, state, cidrsConfig)
		if len(fake.writes()) != writes {
			t.Errorf("the plan changed the peering: %v", fake.writes()[writes:])
		}
	})

	t.Run("older provider state", func(t *testing.T) {
		h, fake := newPeeringHarness(t)
		old := withoutCIDRs(t, createPeering(t, h, cidrConfig))
		writes := len(fake.writes())

		p := h.plan(testPeeringResource, old, cidrsConfig)
		if hasErrors(p.diags) || p.requiresReplace {
			t.Fatalf("plan: replace %v, %s", p.requiresReplace, diagText(p.diags))
		}
		if cidr := applicationVPCInfo(t, p.planned)["cidr"]; !cidr.IsKnown() || stringOf(t, cidr) != "10.0.0.0/16" {
			t.Errorf("cidr is planned as %v, want it to stay 10.0.0.0/16", cidr)
		}
		updated, diags := h.apply(testPeeringResource, old, cidrsConfig)
		if hasErrors(diags) {
			t.Fatalf("apply: %s", diagText(diags))
		}
		requireCIDRs(t, updated, "10.0.0.0/16", "10.0.0.0/16")
		if len(fake.writes()) != writes {
			t.Errorf("the update changed the peering: %v", fake.writes()[writes:])
		}
		// The config that the older provider used plans no change against its own state either.
		requireNoChange(t, h, old, cidrConfig)
	})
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

// The order of cidrs does not matter: a config that lists the same CIDRs in another order plans no
// change.
func TestVPCPeeringCIDRsOrderPlansNoChange(t *testing.T) {
	h, _ := newPeeringHarness(t)
	state := createPeering(t, h, awsPeeringConfig(map[string]interface{}{"cidrs": []string{"10.0.0.0/16", "10.1.0.0/16"}}))
	requireNoChange(t, h, h.read(testPeeringResource, state), awsPeeringConfig(map[string]interface{}{"cidrs": []string{"10.1.0.0/16", "10.0.0.0/16"}}))
}

// A change to the CIDRs replaces the peering, until the provider can edit them. The new peering's
// cidr is the first of its CIDRs in sorted order, as the provider sends them sorted.
func TestVPCPeeringCIDRsChangeReplaces(t *testing.T) {
	for name, tc := range map[string]struct {
		from, to map[string]interface{}
		// wantCIDR is the planned cidr.
		wantCIDR string
	}{
		"cidrs added":    {map[string]interface{}{"cidrs": []string{"10.1.0.0/16"}}, map[string]interface{}{"cidrs": []string{"10.1.0.0/16", "10.0.0.0/16"}}, "10.0.0.0/16"},
		"cidrs replaced": {map[string]interface{}{"cidrs": []string{"10.0.0.0/16"}}, map[string]interface{}{"cidrs": []string{"10.2.0.0/16"}}, "10.2.0.0/16"},
		"cidr changed":   {map[string]interface{}{"cidr": "10.0.0.0/16"}, map[string]interface{}{"cidr": "10.2.0.0/16"}, "10.2.0.0/16"},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := newPeeringHarness(t)
			prior := createPeering(t, h, awsPeeringConfig(tc.from))
			p := h.plan(testPeeringResource, prior, awsPeeringConfig(tc.to))
			if hasErrors(p.diags) {
				t.Fatalf("plan: %s", diagText(p.diags))
			}
			if !p.requiresReplace {
				t.Errorf("the plan does not replace the peering")
			}
			cidr := applicationVPCInfo(t, p.planned)["cidr"]
			if !cidr.IsKnown() || stringOf(t, cidr) != tc.wantCIDR {
				t.Errorf("cidr is planned as %v, want %q", cidr, tc.wantCIDR)
			}
		})
	}
}

func TestVPCPeeringCIDRConfigErrors(t *testing.T) {
	h, _ := newPeeringHarness(t)
	for name, tc := range map[string]struct {
		attrs map[string]interface{}
		want  string
	}{
		"cidr and cidrs": {map[string]interface{}{"cidr": "10.0.0.0/16", "cidrs": []string{"10.0.0.0/16"}}, "cidrs"},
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

// The attributes whose change replaces the peering come from the schema: every attribute a config
// sets, other than cidr and cidrs.
func TestVPCPeeringIdentityPathsFollowSchema(t *testing.T) {
	var got []string
	for _, p := range vpcPeeringIdentityPaths() {
		got = append(got, strings.Join(p, "."))
	}
	want := []string{
		"application_vpc_info.account_id",
		"application_vpc_info.cloud",
		"application_vpc_info.project",
		"application_vpc_info.region",
		"application_vpc_info.vpc_id",
		"name",
		"yugabytedb_vpc_id",
	}
	if !slices.Equal(got, want) {
		t.Errorf("identity paths are %v, want %v", got, want)
	}
}

// An update applies only the move from cidr to cidrs. Any other change fails, and does not write
// the state.
func TestVPCPeeringUpdateRefusesOtherChanges(t *testing.T) {
	h, fake := newPeeringHarness(t)
	config := awsPeeringConfig(map[string]interface{}{"cidrs": []string{"10.0.0.0/16"}})
	state := createPeering(t, h, config)
	writes := len(fake.writes())

	other := awsPeeringConfig(map[string]interface{}{"cidrs": []string{"10.0.0.0/16"}, "vpc_id": "vpc-0def"})
	p := h.plan(testPeeringResource, state, other)
	resp, err := h.srv.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName:     testPeeringResource,
		PriorState:   dynamic(t, h.resourceType(testPeeringResource), state),
		PlannedState: dynamic(t, h.resourceType(testPeeringResource), p.planned),
		Config:       dynamic(t, h.resourceType(testPeeringResource), tfObject(t, h.resourceType(testPeeringResource), other)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !hasErrors(resp.Diagnostics) || !strings.Contains(diagText(resp.Diagnostics), "not currently supported") {
		t.Errorf("got %s, want the update to fail", diagText(resp.Diagnostics))
	}
	if len(fake.writes()) != writes {
		t.Errorf("the update changed the peering: %v", fake.writes()[writes:])
	}
}

// More than one CIDR on GCP fails at plan time. One CIDR, or the deprecated cidr, still works.
func TestVPCPeeringGCPAllowsOneCIDR(t *testing.T) {
	h, _ := newPeeringHarness(t)
	typ := h.resourceType(testPeeringResource)
	gcp := func(infoAttrs map[string]interface{}) map[string]interface{} {
		info := map[string]interface{}{"cloud": "GCP", "project": "gcp-project", "vpc_id": "app-network"}
		for k, v := range infoAttrs {
			info[k] = v
		}
		return map[string]interface{}{"name": "app-peer", "yugabytedb_vpc_id": "aeon-vpc", "application_vpc_info": info}
	}
	for name, tc := range map[string]struct {
		attrs   map[string]interface{}
		wantErr bool
	}{
		"two cidrs": {map[string]interface{}{"cidrs": []string{"10.0.0.0/16", "10.1.0.0/16"}}, true},
		"one cidr":  {map[string]interface{}{"cidrs": []string{"10.0.0.0/16"}}, false},
		"cidr":      {map[string]interface{}{"cidr": "10.0.0.0/16"}, false},
		"no CIDR":   {map[string]interface{}{}, false},
		"AWS, two":  {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			config := gcp(tc.attrs)
			if tc.attrs == nil {
				config = awsPeeringConfig(map[string]interface{}{"cidrs": []string{"10.0.0.0/16", "10.1.0.0/16"}})
			}
			resp, err := h.srv.ValidateResourceConfig(context.Background(), &tfprotov6.ValidateResourceConfigRequest{
				TypeName: testPeeringResource, Config: dynamic(t, typ, tfObject(t, typ, config)),
			})
			if err != nil {
				t.Fatal(err)
			}
			gotErr := strings.Contains(diagText(resp.Diagnostics), "Only one CIDR on GCP")
			if gotErr != tc.wantErr {
				t.Errorf("got %s, want the GCP error %v", diagText(resp.Diagnostics), tc.wantErr)
			}
		})
	}
}
