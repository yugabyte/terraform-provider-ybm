/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	openapiclient "github.com/yugabyte/yugabytedb-managed-go-client-internal"
)

// fakeYcp is a stateful stand-in for the YBM /ycp routes. Every declared resource is reported
// as converged on its latest generation, endpoints with an address, and every cluster with its
// default main branch whether or not it is declared.
type fakeYcp struct {
	mu       sync.Mutex
	managed  map[string][]ampResource // region -> desired
	byoc     map[string]*fakeByocEnv
	requests []string
	bodies   []map[string]interface{}
	// afterWrite, when set, runs after each desired-state write with the lock held, as another
	// client would change it.
	afterWrite func(f *fakeYcp)
	// passwordSet holds the clusters whose password has been set, by a read_write endpoint on main
	// declared with one. As in AMP, it stays set when that endpoint is deleted.
	passwordSet map[string]bool
	// passwordOnEveryWriter makes every branch report that its read_write endpoint must carry a
	// password, as an AMP controller that predates shared passwords does.
	passwordOnEveryWriter bool
	// noPasswordRequired makes branches report nothing about passwords, as an agent that predates
	// the attribute does.
	noPasswordRequired bool
	// afterDesiredRead, when set, runs after each read of a BYOC environment's desired state with
	// the lock held, as another client writing between a client's read and its write.
	afterDesiredRead func(f *fakeYcp, env string)
	// noVersions makes the fake a YCP without optimistic concurrency: reads carry no version and a
	// write that sends expected_version is refused as an unknown field.
	noVersions bool
	// noSharedClusters makes the account one for BYOC clusters, which is refused the shared routes.
	noSharedClusters bool
	// noByocEnvironments makes the account one for shared clusters, which is refused the BYOC routes.
	noByocEnvironments bool
	// observedHook, when set, changes what a read reports, with the lock held: a test makes a
	// resource report what AMP would, such as an error that is retried.
	observedHook func(observed []ampObserved)
	// forked holds, for each fork, the extensions it copied from its parent when it was forked.
	forked map[string]map[string]bool
	// added holds, for each branch, the extensions AMP added to it as declared.
	added map[string]map[string]bool
}

type fakeByocEnv struct {
	state     string
	region    string
	placement string
	desired   []ampResource
}

func newFakeYcp() *fakeYcp {
	return &fakeYcp{managed: map[string][]ampResource{}, byoc: map[string]*fakeByocEnv{}, passwordSet: map[string]bool{}}
}

func (f *fakeYcp) addByocEnv(id, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byoc[id] = &fakeByocEnv{state: state, region: "us-east-1"}
}

func (f *fakeYcp) setByocState(id, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byoc[id].state = state
}

// addByocPool declares a storage pool the way the console does.
func (f *fakeYcp) addByocPool(env, pool string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.byoc[env].desired = append(f.byoc[env].desired, ampResource{Kind: ampKindStoragePool, Name: pool,
		Spec: mustMarshal(ampStoragePoolSpec{OwnerUserID: testAccountID})})
}

// fakeDesiredVersion is the concurrency token of a desired state: like YCP's, a hash of the rows, so
// that every writer moves it.
func fakeDesiredVersion(desired []ampResource) string {
	h := md5.New()
	for _, r := range desired {
		h.Write([]byte(r.Kind + "\x00" + r.Name + "\x00"))
		h.Write(r.Spec)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// fakeUUID stands for the UUID YCP gives an environment next to the ID derived from its name.
func fakeUUID(environmentId string) string {
	return "uuid-" + environmentId
}

func fakeID(name string) string {
	return "id-" + strings.ReplaceAll(name, "/", "-")
}

// bumpGenerations sets each resource's generation the way YCP does: 0 when it appears, +1 when
// its spec changes.
func bumpGenerations(before, after []ampResource) {
	for i := range after {
		prev, ok := findAmpDesired(before, after[i].Kind, after[i].Name)
		switch {
		case !ok:
			after[i].Generation = 0
		case !bytes.Equal(prev.Spec, after[i].Spec):
			after[i].Generation = prev.Generation + 1
		default:
			after[i].Generation = prev.Generation
		}
	}
}

// fakeObserved reports every declared resource as AMP applied it, with the service's defaults
// for what the spec leaves out.
func fakeObserved(desired []ampResource) []ampObserved {
	var observed []ampObserved
	for _, r := range desired {
		attrs := map[string]string{"id": fakeID(r.Name)}
		// Like the controller, which stamps applied_generation only once it has applied a change.
		if r.Generation > 0 {
			attrs["applied_generation"] = strconv.FormatInt(r.Generation, 10)
		}
		switch r.Kind {
		case ampKindCluster:
			var spec ampClusterSpec
			_ = json.Unmarshal(r.Spec, &spec)
			attrs["pg_version"], attrs["engine"] = "18", "postgres"
			if spec.PgVersion != 0 {
				attrs["pg_version"] = strconv.FormatInt(spec.PgVersion, 10)
			}
			if spec.Engine != "" {
				attrs["engine"] = spec.Engine
			}
		case ampKindEndpoint:
			var spec ampEndpointSpec
			_ = json.Unmarshal(r.Spec, &spec)
			leaf := r.Name[strings.LastIndex(r.Name, "/")+1:]
			attrs["address"] = leaf + ".amp.example.com:5432"
			attrs["tls_ca_crt"] = "CA"
			attrs["role"], attrs["cpu"], attrs["connectivity_mode"] = ampRoleReadOnly, "2", "cluster_ip"
			if spec.Role != "" {
				attrs["role"] = spec.Role
			}
			if spec.Resources != nil && spec.Resources.CPU != "" {
				attrs["cpu"] = spec.Resources.CPU
			}
			attrs["memory"], _ = ampDefaultMemory(attrs["cpu"])
			if spec.Resources != nil && spec.Resources.Memory != "" {
				attrs["memory"] = spec.Resources.Memory
			}
			if spec.Connectivity != nil && spec.Connectivity.Mode != "" {
				attrs["connectivity_mode"] = spec.Connectivity.Mode
			}
			// As AMP, refuse a setting name it does not know. Tests name such a setting with this prefix.
			refused := ""
			for daemon, settings := range map[string]*map[string]interface{}{"pageserver_settings": spec.PageserverSettings, "safekeeper_settings": spec.SafekeeperSettings} {
				for key := range derefSettings(settings) {
					if strings.HasPrefix(key, "unknown") {
						refused = fmt.Sprintf("HTTP 400: %s: unknown key %q (invalid_argument)", daemon, key)
					}
				}
			}
			if refused != "" {
				observed = append(observed, ampObserved{Kind: r.Kind, ID: r.Kind + "/" + r.Name, State: ampStateRejected, Attrs: attrs, Error: refused})
				continue
			}
			// As AMP, refuse allowed CIDRs on an endpoint reachable only inside its cluster.
			if spec.Connectivity != nil && attrs["connectivity_mode"] == ampConnectivityClusterIP &&
				spec.Connectivity.AllowedCidrs != nil && len(*spec.Connectivity.AllowedCidrs) > 0 {
				observed = append(observed, ampObserved{Kind: r.Kind, ID: r.Kind + "/" + r.Name, State: "rejected", Attrs: attrs,
					Error: "HTTP 400: connectivity.allowed_cidrs does not apply to cluster_ip (invalid_request)"})
				continue
			}
		}
		observed = append(observed, ampObserved{Kind: r.Kind, ID: r.Kind + "/" + r.Name, State: ampStateReady, Attrs: attrs})
		main := r.Name + "/" + ampDefaultBranch
		if _, declared := findAmpDesired(desired, ampKindBranch, main); r.Kind == ampKindCluster && !declared {
			observed = append(observed, ampObserved{Kind: ampKindBranch, ID: ampKindBranch + "/" + main, State: ampStateReady, Attrs: map[string]string{"id": fakeID(main)}})
		}
	}
	return observed
}

func derefSettings(m *map[string]interface{}) map[string]interface{} {
	if m == nil {
		return nil
	}
	return *m
}

// fakeEngineExtensions are the extensions an engine brings, as AMP's catalog resolves it.
var fakeEngineExtensions = map[string][]string{"aidb": {"age", "pg_cron", "pgvector"}}

// fakeUnknownExtension reports whether AMP's catalog lacks an extension. Tests name such an
// extension with this prefix.
// fakeRefusal returns the error YCP answers a write with, for what it refuses to have declared: a
// write lease on a branch that does not exist yet, and scheduling on an endpoint of a shared
// cluster.
func fakeRefusal(before, after []ampResource, shared bool) error {
	for _, r := range after {
		var spec map[string]json.RawMessage
		_ = json.Unmarshal(r.Spec, &spec)
		_, existed := findAmpDesired(before, r.Kind, r.Name)
		if r.Kind == ampKindBranch && !existed && spec["write_token_settings"] != nil {
			return &ycpError{StatusCode: http.StatusBadRequest, Message: fmt.Sprintf(
				`{"code":"VALIDATION_ERROR","message":"validation error: branch %q: write_token_settings cannot be declared until the branch exists"}`, r.Name)}
		}
		if r.Kind == ampKindEndpoint && shared && (spec["tolerations"] != nil || spec["topology_spread_constraints"] != nil) {
			return &ycpError{StatusCode: http.StatusBadRequest, Message: `{"code":"VALIDATION_ERROR","message":"validation error: ` +
				`tolerations and topology_spread_constraints is available on BYOC environments only"}`}
		}
	}
	return nil
}

func fakeUnknownExtension(name string) bool {
	return strings.HasPrefix(name, "missing_")
}

// branchExtensions reports each branch's extensions as AMP has them: main has those its cluster
// was created with and those its engine brings, a fork has its parent's as they were when it was
// forked, and each has those declared on it that the catalog has. As AMP, a branch that declares
// an extension the catalog lacks, or does not declare all of those it has, is drift.
func (f *fakeYcp) branchExtensions(scope string, desired []ampResource, observed []ampObserved) {
	specs := map[string]ampBranchSpec{}
	for _, r := range desired {
		if r.Kind == ampKindBranch {
			var spec ampBranchSpec
			_ = json.Unmarshal(r.Spec, &spec)
			specs[r.Name] = spec
		}
	}
	byID := map[string]string{}
	present := map[string]bool{}
	for _, o := range observed {
		if o.Kind == ampKindBranch {
			name := strings.TrimPrefix(o.ID, ampKindBranch+"/")
			byID[o.Attrs["id"]] = name
			present[scope+"|"+name] = true
		}
	}
	if f.forked == nil {
		f.forked, f.added = map[string]map[string]bool{}, map[string]map[string]bool{}
	}
	for key := range f.forked {
		if strings.HasPrefix(key, scope+"|") && !present[key] {
			delete(f.forked, key)
		}
	}
	for key := range f.added {
		if strings.HasPrefix(key, scope+"|") && !present[key] {
			delete(f.added, key)
		}
	}
	var applied func(branch string) map[string]bool
	// given returns the extensions AMP gave the branch, apart from those declared on it.
	given := func(branch string) map[string]bool {
		got := map[string]bool{}
		cluster, name, _ := cutLast(branch)
		if name == ampDefaultBranch {
			if r, ok := findAmpDesired(desired, ampKindCluster, cluster); ok {
				var cs ampClusterSpec
				_ = json.Unmarshal(r.Spec, &cs)
				for _, e := range append(append([]string{}, cs.Extensions...), fakeEngineExtensions[cs.Engine]...) {
					got[e] = true
				}
			}
			return got
		}
		// A fork copies its parent's when it is forked, the first time it is seen.
		if copied, ok := f.forked[scope+"|"+branch]; ok {
			return copied
		}
		parent := cluster + "/" + ampDefaultBranch
		if id := specs[branch].ParentBranchID; id != "" {
			parent = byID[id]
		}
		for e := range applied(parent) {
			got[e] = true
		}
		f.forked[scope+"|"+branch] = got
		return got
	}
	// applied returns the extensions the branch has. As AMP, a declaration that names one the
	// catalog lacks is held back whole, and an extension once added stays.
	applied = func(branch string) map[string]bool {
		key := scope + "|" + branch
		if f.added[key] == nil {
			f.added[key] = map[string]bool{}
		}
		unknown := false
		for _, e := range specs[branch].Extensions {
			unknown = unknown || fakeUnknownExtension(e)
		}
		if !unknown {
			for _, e := range specs[branch].Extensions {
				f.added[key][e] = true
			}
		}
		has := map[string]bool{}
		for e := range given(branch) {
			has[e] = true
		}
		for e := range f.added[key] {
			has[e] = true
		}
		return has
	}
	for i, o := range observed {
		if o.Kind != ampKindBranch {
			continue
		}
		branch := strings.TrimPrefix(o.ID, ampKindBranch+"/")
		has := applied(branch)
		declared := map[string]bool{}
		var unknown []string
		for _, e := range specs[branch].Extensions {
			declared[e] = true
			if fakeUnknownExtension(e) {
				unknown = append(unknown, e)
			}
		}
		var names, missing []string
		for e := range has {
			names = append(names, e)
			if len(declared) > 0 && !declared[e] {
				missing = append(missing, e)
			}
		}
		sort.Strings(names)
		sort.Strings(missing)
		if len(names) > 0 {
			observed[i].Attrs["extensions"] = strings.Join(names, ",")
		}
		switch {
		case len(unknown) > 0:
			observed[i].State = "drift"
			observed[i].Error = fmt.Sprintf("update branch %q: extensions %s are not in the catalog", branch, strings.Join(unknown, ","))
		case len(missing) > 0:
			observed[i].State = "drift"
			observed[i].Error = fmt.Sprintf("update branch %q: extensions %s are enabled and cannot be removed", branch, strings.Join(missing, ","))
		}
	}
}

// notePasswords records the clusters of a scope (a region or a BYOC environment) whose password a
// read_write endpoint on main sets, and forgets the clusters that are gone.
func (f *fakeYcp) notePasswords(scope string, desired []ampResource) {
	for key := range f.passwordSet {
		if cluster, ok := strings.CutPrefix(key, scope+"|"); ok {
			if _, declared := findAmpDesired(desired, ampKindCluster, cluster); !declared {
				delete(f.passwordSet, key)
			}
		}
	}
	for _, r := range desired {
		branch, _, ok := cutLast(r.Name)
		cluster, branchName, _ := cutLast(branch)
		if r.Kind != ampKindEndpoint || !ok || branchName != ampDefaultBranch {
			continue
		}
		var spec ampEndpointSpec
		if json.Unmarshal(r.Spec, &spec) == nil && spec.Role == ampRoleReadWrite && spec.Password != "" {
			f.passwordSet[scope+"|"+cluster] = true
		}
	}
}

// cutLast splits a resource path at its last slash.
func cutLast(name string) (parent, leaf string, ok bool) {
	i := strings.LastIndex(name, "/")
	if i < 0 {
		return "", name, false
	}
	return name[:i], name[i+1:], true
}

// observed is fakeObserved plus what each branch reports about its password: main needs one until
// the cluster's is set, and a fork shares the cluster's.
func (f *fakeYcp) observed(scope string, desired []ampResource) []ampObserved {
	observed := fakeObserved(desired)
	f.branchExtensions(scope, desired, observed)
	for _, o := range observed {
		if o.Kind != ampKindBranch || f.noPasswordRequired {
			continue
		}
		cluster, branchName, _ := cutLast(strings.TrimPrefix(o.ID, ampKindBranch+"/"))
		required := f.passwordOnEveryWriter || (branchName == ampDefaultBranch && !f.passwordSet[scope+"|"+cluster])
		o.Attrs["password_required"] = strconv.FormatBool(required)
	}
	if f.observedHook != nil {
		f.observedHook(observed)
	}
	return observed
}

// fastByocConflictRetries makes a refused desired-state write retry without waiting.
func fastByocConflictRetries(t *testing.T) {
	byocDesiredConflictBackoff = time.Millisecond
	t.Cleanup(func() { byocDesiredConflictBackoff = 250 * time.Millisecond })
}

func copyResources(in []ampResource) []ampResource {
	out := make([]ampResource, len(in))
	copy(out, in)
	return out
}

func (f *fakeYcp) write(w http.ResponseWriter, status int, data interface{}) {
	w.WriteHeader(status)
	if data != nil {
		json.NewEncoder(w).Encode(map[string]interface{}{"data": data})
	}
}

func (f *fakeYcp) fail(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	if e, ok := err.(*ycpError); ok {
		status = e.StatusCode
	}
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]interface{}{"error": map[string]interface{}{"status": status, "detail": err.Error()}})
}

func (f *fakeYcp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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
		f.write(w, http.StatusOK, map[string]interface{}{
			"spec": map[string]string{"name": "test"},
			"info": map[string]string{"id": testAccountID},
		})
		return
	}
	prefix := "/api/public/v1/accounts/" + testAccountID + "/ycp"
	route := strings.TrimPrefix(r.URL.Path, prefix)

	switch {
	case route == "/clusters" && f.noSharedClusters:
		f.fail(w, &ycpError{StatusCode: http.StatusForbidden, Message: "Operation is not available for this account"})
	case route == "/clusters":
		f.serveManaged(w, r, body)
	case strings.HasPrefix(route, "/environments") && f.noByocEnvironments:
		f.fail(w, &ycpError{StatusCode: http.StatusForbidden, Message: "Operation is not available for this account"})
	case route == "/environments" && r.Method == http.MethodPost:
		var req struct {
			Name      string `json:"name"`
			Placement string `json:"placement"`
		}
		_ = json.Unmarshal(body, &req)
		id := byocEnvironmentID(req.Name)
		if _, ok := f.byoc[id]; ok {
			f.fail(w, &ycpError{StatusCode: http.StatusConflict, Message: "name already claimed"})
			return
		}
		placement := req.Placement
		if placement == "" {
			placement = "cloud"
		}
		f.byoc[id] = &fakeByocEnv{state: "PENDING", placement: placement}
		f.write(w, http.StatusCreated, map[string]interface{}{
			"environment": map[string]interface{}{"uuid": fakeUUID(id), "id": id, "state": "PENDING", "placement": placement},
			"api_key":     "key-" + id, "install_hint": "helm upgrade --install",
		})
	case strings.HasPrefix(route, "/environments/"):
		rest := strings.TrimPrefix(route, "/environments/")
		id, sub, _ := strings.Cut(rest, "/")
		id, _ = url.PathUnescape(id)
		env, ok := f.byoc[id]
		if !ok {
			f.fail(w, &ycpError{StatusCode: http.StatusNotFound, Message: "environment not found"})
			return
		}
		switch {
		case sub == "" && r.Method == http.MethodGet:
			f.write(w, http.StatusOK, map[string]interface{}{"uuid": fakeUUID(id), "id": id, "state": env.state, "region": env.region, "placement": env.placement,
				"resources": f.observed("byoc:"+id, env.desired)})
		case sub == "" && r.Method == http.MethodDelete:
			env.state = byocEnvironmentDeregistered
			f.write(w, http.StatusNoContent, nil)
		case sub == "desired" && r.Method == http.MethodGet:
			read := map[string]interface{}{"resources": copyResources(env.desired)}
			if !f.noVersions {
				read["version"] = fakeDesiredVersion(env.desired)
			}
			f.write(w, http.StatusOK, read)
			if f.afterDesiredRead != nil {
				f.afterDesiredRead(f, id)
			}
		case sub == "desired" && r.Method == http.MethodPost:
			var req struct {
				Resources       []ampResource `json:"resources"`
				ExpectedVersion *string       `json:"expected_version"`
			}
			_ = json.Unmarshal(body, &req)
			switch {
			case f.noVersions && req.ExpectedVersion != nil:
				f.fail(w, &ycpError{StatusCode: http.StatusBadRequest, Message: `{"code":"VALIDATION_ERROR","message":"unknown field \"expected_version\""}`})
				return
			case f.noVersions:
				// Unconditional, as before optimistic concurrency.
			case req.ExpectedVersion == nil:
				// As YCP run with --require-expected-version, so that no write of the provider's
				// goes without a version.
				f.fail(w, &ycpError{StatusCode: http.StatusBadRequest, Message: `{"code":"EXPECTED_VERSION_REQUIRED","message":"expected_version is required"}`})
				return
			case *req.ExpectedVersion != fakeDesiredVersion(env.desired):
				f.fail(w, &ycpError{StatusCode: http.StatusConflict, Message: `{"code":"VERSION_CONFLICT","message":"the desired state has changed since it was read"}`})
				return
			}
			if err := fakeRefusal(env.desired, req.Resources, false); err != nil {
				f.fail(w, err)
				return
			}
			bumpGenerations(env.desired, req.Resources)
			env.desired = req.Resources
			f.notePasswords("byoc:"+id, env.desired)
			if f.afterWrite != nil {
				f.afterWrite(f)
			}
			f.write(w, http.StatusAccepted, map[string]interface{}{"version": fakeDesiredVersion(env.desired)})
		default:
			f.fail(w, &ycpError{StatusCode: http.StatusNotFound, Message: "no route"})
		}
	default:
		f.fail(w, &ycpError{StatusCode: http.StatusNotFound, Message: "no route " + r.URL.Path})
	}
}

func (f *fakeYcp) serveManaged(w http.ResponseWriter, r *http.Request, body []byte) {
	if r.Method == http.MethodGet {
		regions := make([]string, 0, len(f.managed))
		for region := range f.managed {
			regions = append(regions, region)
		}
		sort.Strings(regions)
		envs := []ampEnvironmentResources{}
		for _, region := range regions {
			envs = append(envs, ampEnvironmentResources{EnvironmentID: "managed-" + region, Region: region,
				Desired: f.managed[region], Observed: f.observed("managed:"+region, f.managed[region])})
		}
		f.write(w, http.StatusOK, map[string]interface{}{"environments": envs})
		return
	}
	intent := map[string]string{http.MethodPost: ampIntentCreate, http.MethodPut: ampIntentUpdate, http.MethodPatch: ampIntentDelete}[r.Method]
	var patch struct {
		Regions []struct {
			Region    string         `json:"region"`
			Resources []ampPatchItem `json:"resources"`
		} `json:"regions"`
	}
	if err := json.Unmarshal(body, &patch); err != nil || len(patch.Regions) == 0 {
		f.fail(w, &ycpError{StatusCode: http.StatusBadRequest, Message: "bad patch"})
		return
	}
	for _, region := range patch.Regions {
		before := copyResources(f.managed[region.Region])
		// The real route carries no storage pool row in the response; the pool is implied.
		after, err := applyAmpIntent(copyResources(before), intent, region.Resources)
		if err == nil {
			err = fakeRefusal(before, after, true)
		}
		if err != nil {
			f.fail(w, err)
			return
		}
		bumpGenerations(before, after)
		f.managed[region.Region] = after
		f.notePasswords("managed:"+region.Region, after)
	}
	if f.afterWrite != nil {
		f.afterWrite(f)
	}
	f.write(w, http.StatusOK, map[string]interface{}{"environments": []interface{}{}})
}

// --- A minimal Terraform core over the protocol server ---

type tfHarness struct {
	t    *testing.T
	srv  tfprotov6.ProviderServer
	fake *fakeYcp
	// host is where the fake YCP listens.
	host string
	// private holds the private state Terraform keeps with each state value, by its String.
	private map[string][]byte
}

// privateOf returns the private state kept with a state value.
func (h *tfHarness) privateOf(state tftypes.Value) []byte {
	if state.Type() == nil || state.IsNull() || h.private == nil {
		return nil
	}
	return h.private[state.String()]
}

// keepPrivate keeps private state with a state value, as Terraform does.
func (h *tfHarness) keepPrivate(state tftypes.Value, private []byte) {
	if state.Type() == nil || state.IsNull() {
		return
	}
	if h.private == nil {
		h.private = map[string][]byte{}
	}
	h.private[state.String()] = private
}

func newTfHarness(t *testing.T) *tfHarness {
	t.Helper()
	ampPollInterval = time.Millisecond
	t.Cleanup(func() { ampPollInterval = 10 * time.Second })
	fastByocConflictRetries(t)

	fake := newFakeYcp()
	h := newTfHarnessFor(t, fake)
	h.fake = fake
	return h
}

// newTfHarnessFor returns a harness whose provider uses the API that handler serves.
func newTfHarnessFor(t *testing.T, handler http.Handler) *tfHarness {
	t.Helper()
	server := httptest.NewServer(handler)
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
	return &tfHarness{t: t, srv: srv, host: u.Host}
}

// client returns an API client of the fake YCP, for calling the provider's functions directly.
func (h *tfHarness) client() *openapiclient.APIClient {
	cfg := openapiclient.NewConfiguration()
	cfg.Host = h.host
	cfg.Scheme = "http"
	cfg.UserAgent = "terraform-provider-ybm/test"
	client := openapiclient.NewAPIClient(cfg)
	client.GetConfig().AddDefaultHeader("Authorization", "Bearer token")
	return client
}

// with returns the harness reporting to t, for use from a subtest: a failure in another goroutine
// than the test's cannot stop it.
func (h *tfHarness) with(t *testing.T) *tfHarness {
	return &tfHarness{t: t, srv: h.srv, fake: h.fake, host: h.host}
}

func dynamic(t *testing.T, typ tftypes.Type, v tftypes.Value) *tfprotov6.DynamicValue {
	dv, err := tfprotov6.NewDynamicValue(typ, v)
	if err != nil {
		t.Fatal(err)
	}
	return &dv
}

func hasErrors(diags []*tfprotov6.Diagnostic) bool {
	for _, d := range diags {
		if d.Severity == tfprotov6.DiagnosticSeverityError {
			return true
		}
	}
	return false
}

func diagText(diags []*tfprotov6.Diagnostic) string {
	var parts []string
	for _, d := range diags {
		parts = append(parts, d.Summary+": "+d.Detail)
	}
	return strings.Join(parts, "; ")
}

// unknown stands for a configuration value that is not known until apply, such as the ID of a
// resource being replaced.
type unknown struct{}

func tfValue(t *testing.T, typ tftypes.Type, v interface{}) tftypes.Value {
	if v == nil {
		return tftypes.NewValue(typ, nil)
	}
	if _, ok := v.(unknown); ok {
		return tftypes.NewValue(typ, tftypes.UnknownValue)
	}
	switch {
	case typ.Is(tftypes.String), typ.Is(tftypes.Bool):
		return tftypes.NewValue(typ, v)
	case typ.Is(tftypes.Number):
		return tftypes.NewValue(typ, big.NewFloat(float64(v.(int))))
	case typ.Is(tftypes.Object{}):
		return tfObject(t, typ, v.(map[string]interface{}))
	case typ.Is(tftypes.List{}), typ.Is(tftypes.Set{}):
		var elem tftypes.Type
		if l, ok := typ.(tftypes.List); ok {
			elem = l.ElementType
		} else {
			elem = typ.(tftypes.Set).ElementType
		}
		vals := []tftypes.Value{}
		if items, ok := v.([]map[string]interface{}); ok {
			for _, item := range items {
				vals = append(vals, tfValue(t, elem, item))
			}
			return tftypes.NewValue(typ, vals)
		}
		for _, s := range v.([]string) {
			vals = append(vals, tftypes.NewValue(elem, s))
		}
		return tftypes.NewValue(typ, vals)
	case typ.Is(tftypes.Map{}):
		elem := typ.(tftypes.Map).ElementType
		vals := map[string]tftypes.Value{}
		for k, s := range v.(map[string]string) {
			vals[k] = tftypes.NewValue(elem, s)
		}
		return tftypes.NewValue(typ, vals)
	}
	t.Fatalf("unsupported type %v", typ)
	return tftypes.Value{}
}

func tfObject(t *testing.T, typ tftypes.Type, attrs map[string]interface{}) tftypes.Value {
	attrs = nestDotted(attrs)
	obj := typ.(tftypes.Object)
	vals := map[string]tftypes.Value{}
	for name, at := range obj.AttributeTypes {
		vals[name] = tfValue(t, at, attrs[name])
	}
	for name := range attrs {
		if _, ok := obj.AttributeTypes[name]; !ok {
			t.Fatalf("unknown attribute %s", name)
		}
	}
	return tftypes.NewValue(typ, vals)
}

func (h *tfHarness) schema(name string) *tfprotov6.Schema {
	schemas, err := h.srv.GetProviderSchema(context.Background(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		h.t.Fatal(err)
	}
	s, ok := schemas.ResourceSchemas[name]
	if !ok {
		h.t.Fatalf("resource %s is not registered", name)
	}
	return s
}

func (h *tfHarness) resourceType(name string) tftypes.Type {
	return h.schema(name).ValueType()
}

type tfPlanResult struct {
	planned         tftypes.Value
	private         []byte
	requiresReplace bool
	diags           []*tfprotov6.Diagnostic
}

// proposeAttrs returns the configured object with each null computed attribute taken from the
// prior one, also inside nested objects and, by index, inside the objects of nested lists.
func proposeAttrs(attrs []*tfprotov6.SchemaAttribute, prior, config tftypes.Value) tftypes.Value {
	if config.IsNull() || !config.IsKnown() || prior.IsNull() || !prior.IsKnown() {
		return config
	}
	var priorAttrs, cfgAttrs map[string]tftypes.Value
	_ = prior.As(&priorAttrs)
	_ = config.As(&cfgAttrs)
	// As returns the object's own map, which the configuration still holds.
	merged := map[string]tftypes.Value{}
	for k, v := range cfgAttrs {
		merged[k] = v
	}
	for _, a := range attrs {
		v, p := cfgAttrs[a.Name], priorAttrs[a.Name]
		if v.IsNull() {
			if a.Computed {
				merged[a.Name] = p
			}
			continue
		}
		if a.NestedType == nil {
			continue
		}
		switch {
		case v.Type().Is(tftypes.Object{}):
			merged[a.Name] = proposeAttrs(a.NestedType.Attributes, p, v)
		case v.Type().Is(tftypes.List{}) && v.IsKnown() && !p.IsNull() && p.IsKnown():
			var items, priorItems []tftypes.Value
			_ = v.As(&items)
			_ = p.As(&priorItems)
			proposed := append([]tftypes.Value{}, items...)
			for i := 0; i < len(items) && i < len(priorItems); i++ {
				proposed[i] = proposeAttrs(a.NestedType.Attributes, priorItems[i], items[i])
			}
			merged[a.Name] = tftypes.NewValue(v.Type(), proposed)
		}
	}
	return tftypes.NewValue(config.Type(), merged)
}

// plan mirrors Terraform core: the proposed state is the config with each null computed attribute
// taken from the prior state.
func (h *tfHarness) plan(name string, prior tftypes.Value, config map[string]interface{}) tfPlanResult {
	ctx := context.Background()
	typ := h.resourceType(name)
	cfg := tfObject(h.t, typ, config)
	proposed := cfg
	if !prior.IsNull() {
		proposed = proposeAttrs(h.schema(name).Block.Attributes, prior, cfg)
	}
	// Terraform validates the configuration before it plans.
	validated, err := h.srv.ValidateResourceConfig(ctx, &tfprotov6.ValidateResourceConfigRequest{TypeName: name, Config: dynamic(h.t, typ, cfg)})
	if err != nil {
		h.t.Fatal(err)
	}
	if hasErrors(validated.Diagnostics) {
		return tfPlanResult{diags: validated.Diagnostics}
	}
	resp, err := h.srv.PlanResourceChange(ctx, &tfprotov6.PlanResourceChangeRequest{
		TypeName: name, PriorState: dynamic(h.t, typ, prior), ProposedNewState: dynamic(h.t, typ, proposed), Config: dynamic(h.t, typ, cfg),
		PriorPrivate: h.privateOf(prior),
	})
	if err != nil {
		h.t.Fatal(err)
	}
	res := tfPlanResult{diags: resp.Diagnostics, private: resp.PlannedPrivate, requiresReplace: len(resp.RequiresReplace) > 0}
	if resp.PlannedState != nil {
		res.planned, _ = resp.PlannedState.Unmarshal(typ)
	}
	return res
}

// apply plans and applies a create or update and returns the new state, with the errors that
// stopped it or the warnings it gave.
func (h *tfHarness) apply(name string, prior tftypes.Value, config map[string]interface{}) (tftypes.Value, []*tfprotov6.Diagnostic) {
	h.t.Helper()
	typ := h.resourceType(name)
	if prior.Type() == nil {
		prior = tftypes.NewValue(typ, nil)
	}
	p := h.plan(name, prior, config)
	if hasErrors(p.diags) {
		return prior, p.diags
	}
	resp, err := h.srv.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName: name, PriorState: dynamic(h.t, typ, prior), PlannedState: dynamic(h.t, typ, p.planned),
		Config: dynamic(h.t, typ, tfObject(h.t, typ, config)), PlannedPrivate: p.private,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	if hasErrors(resp.Diagnostics) {
		// Terraform keeps the state an apply returns with its errors: the prior one for an update
		// the provider did not record, and a created resource's, which it then marks tainted.
		if resp.NewState != nil {
			if state, err := resp.NewState.Unmarshal(typ); err == nil && !state.IsNull() {
				return state, resp.Diagnostics
			}
		}
		return prior, resp.Diagnostics
	}
	state, _ := resp.NewState.Unmarshal(typ)
	h.keepPrivate(state, resp.Private)
	h.requireConsistent(name, p.planned, state)
	// Only warnings are left, the plan's and the apply's.
	return state, append(p.diags, resp.Diagnostics...)
}

// requireConsistent fails the test where Terraform would fail the apply with "Provider produced
// inconsistent result after apply": a value known in the plan that the new state does not match.
func (h *tfHarness) requireConsistent(name string, planned, state tftypes.Value) {
	h.t.Helper()
	var plannedAttrs, stateAttrs map[string]tftypes.Value
	_ = planned.As(&plannedAttrs)
	_ = state.As(&stateAttrs)
	for k, v := range plannedAttrs {
		h.requireConsistentValue(name, k, v, stateAttrs[k])
	}
}

// requireConsistentValue checks one planned value against the new state, and the attributes of a
// nested object one by one, since an object with an unknown attribute, such as a computed state,
// is not fully known as a whole.
func (h *tfHarness) requireConsistentValue(name, at string, planned, state tftypes.Value) {
	h.t.Helper()
	if planned.IsFullyKnown() {
		if !planned.Equal(state) {
			h.t.Errorf("%s: inconsistent result after apply: %s was planned as %v but is %v", name, at, planned, state)
		}
		return
	}
	if !planned.IsKnown() || planned.IsNull() {
		return
	}
	if planned.Type().Is(tftypes.List{}) {
		var plannedItems, stateItems []tftypes.Value
		_ = planned.As(&plannedItems)
		if !state.IsNull() && state.IsKnown() {
			_ = state.As(&stateItems)
		}
		if len(plannedItems) != len(stateItems) {
			h.t.Errorf("%s: inconsistent result after apply: %s was planned with %d items but has %d", name, at, len(plannedItems), len(stateItems))
			return
		}
		for i := range plannedItems {
			h.requireConsistentValue(name, fmt.Sprintf("%s[%d]", at, i), plannedItems[i], stateItems[i])
		}
		return
	}
	if !planned.Type().Is(tftypes.Object{}) {
		return
	}
	var plannedAttrs, stateAttrs map[string]tftypes.Value
	_ = planned.As(&plannedAttrs)
	if !state.IsNull() && state.IsKnown() {
		_ = state.As(&stateAttrs)
	}
	for k, v := range plannedAttrs {
		h.requireConsistentValue(name, at+"."+k, v, stateAttrs[k])
	}
}

func (h *tfHarness) destroy(name string, prior tftypes.Value) []*tfprotov6.Diagnostic {
	typ := h.resourceType(name)
	null := tftypes.NewValue(typ, nil)
	resp, err := h.srv.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName: name, PriorState: dynamic(h.t, typ, prior), PlannedState: dynamic(h.t, typ, null), Config: dynamic(h.t, typ, null),
	})
	if err != nil {
		h.t.Fatal(err)
	}
	return resp.Diagnostics
}

func (h *tfHarness) read(name string, prior tftypes.Value) tftypes.Value {
	typ := h.resourceType(name)
	resp, err := h.srv.ReadResource(context.Background(), &tfprotov6.ReadResourceRequest{
		TypeName: name, CurrentState: dynamic(h.t, typ, prior), Private: h.privateOf(prior),
	})
	if err != nil || hasErrors(resp.Diagnostics) {
		h.t.Fatalf("read %s: %v %s", name, err, diagText(resp.Diagnostics))
	}
	state, _ := resp.NewState.Unmarshal(typ)
	h.keepPrivate(state, resp.Private)
	return state
}

// importState imports a resource by its ID and reads it, as terraform import does.
func (h *tfHarness) importState(name, id string) tftypes.Value {
	typ := h.resourceType(name)
	resp, err := h.srv.ImportResourceState(context.Background(), &tfprotov6.ImportResourceStateRequest{TypeName: name, ID: id})
	if err != nil || hasErrors(resp.Diagnostics) || len(resp.ImportedResources) != 1 {
		h.t.Fatalf("import %s %s: %v %s", name, id, err, diagText(resp.Diagnostics))
	}
	imported, _ := resp.ImportedResources[0].State.Unmarshal(typ)
	h.keepPrivate(imported, resp.ImportedResources[0].Private)
	return h.read(name, imported)
}

// nestDotted turns a key such as "main_branch.extensions" into the attribute of a nested object.
// A nested object whose attributes are all nil is nil, as a removed one is.
func nestDotted(attrs map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	nested := map[string]map[string]interface{}{}
	for k, v := range attrs {
		parent, child, ok := strings.Cut(k, ".")
		if !ok {
			out[k] = v
			continue
		}
		if nested[parent] == nil {
			nested[parent] = map[string]interface{}{}
		}
		nested[parent][child] = v
	}
	for parent, children := range nested {
		set := false
		for _, v := range children {
			set = set || v != nil
		}
		if set {
			out[parent] = children
		}
	}
	return out
}

// attrsAt returns the attributes of the object that holds a possibly dotted attribute, and the
// attribute's name in it.
func attrsAt(state tftypes.Value, name string) (map[string]tftypes.Value, string) {
	var attrs map[string]tftypes.Value
	_ = state.As(&attrs)
	for {
		parent, child, ok := strings.Cut(name, ".")
		if !ok {
			return attrs, name
		}
		var inner map[string]tftypes.Value
		if v, found := attrs[parent]; found && !v.IsNull() && v.IsKnown() {
			_ = v.As(&inner)
		}
		attrs, name = inner, child
	}
}

func attrString(t *testing.T, state tftypes.Value, name string) string {
	var attrs map[string]tftypes.Value
	if err := state.As(&attrs); err != nil {
		t.Fatal(err)
	}
	attrs, name = attrsAt(state, name)
	var s string
	if attrs[name].IsNull() {
		return ""
	}
	if err := attrs[name].As(&s); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return s
}

func attrStringMap(t *testing.T, state tftypes.Value, name string) map[string]string {
	attrs, name := attrsAt(state, name)
	if attrs[name].IsNull() {
		return nil
	}
	var elems map[string]tftypes.Value
	_ = attrs[name].As(&elems)
	out := map[string]string{}
	for k, v := range elems {
		var s string
		_ = v.As(&s)
		out[k] = s
	}
	return out
}

func attrStrings(t *testing.T, state tftypes.Value, name string) []string {
	attrs, name := attrsAt(state, name)
	if attrs[name].IsNull() {
		return nil
	}
	var elems []tftypes.Value
	_ = attrs[name].As(&elems)
	var out []string
	for _, v := range elems {
		var s string
		_ = v.As(&s)
		out = append(out, s)
	}
	return out
}
