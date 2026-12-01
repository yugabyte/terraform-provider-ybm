/*
 * Copyright © 2022-present Yugabyte, Inc. All Rights Reserved.
 * SPDX-License-Identifier: Apache-2.0
 */
package managed

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func desiredNames(resources []ampResource) []string {
	names := make([]string, 0, len(resources))
	for _, r := range resources {
		names = append(names, r.Kind+":"+r.Name)
	}
	return names
}

func TestApplyAmpIntentMatchesManagedPatchSemantics(t *testing.T) {
	foreign := ampResource{Kind: ampKindCluster, Name: "other-pool/legacy", Spec: json.RawMessage(`{"pg_version":16}`), Generation: 4}
	desired := []ampResource{foreign}

	create := func(kind, name string, spec interface{}) {
		t.Helper()
		var err error
		desired, err = applyAmpIntent(desired, ampIntentCreate, []ampPatchItem{{Kind: kind, Name: name, Spec: spec}})
		if err != nil {
			t.Fatal(err)
		}
	}
	create(ampKindCluster, "p/a", map[string]int{"pg_version": 18})
	create(ampKindEndpoint, "p/a/main/primary", map[string]interface{}{"role": "read_write", "resources": map[string]string{"cpu": "2", "memory": "16Gi"}})
	create(ampKindBranch, "p/a/dev", map[string]interface{}{})
	create(ampKindEndpoint, "p/a/dev/rw", map[string]interface{}{})
	create(ampKindCluster, "p/ab", map[string]int{"pg_version": 18})

	got := strings.Join(desiredNames(desired), ",")
	want := "cluster:other-pool/legacy,cluster:p/a,endpoint:p/a/main/primary,branch:p/a/dev,endpoint:p/a/dev/rw,cluster:p/ab"
	if got != want {
		t.Errorf("desired = %s", got)
	}
	if string(desired[0].Spec) != `{"pg_version":16}` || desired[0].Generation != 4 {
		t.Errorf("foreign resource changed: %+v", desired[0])
	}

	// A create of an existing resource is a conflict, an update of a missing one is not found.
	_, err := applyAmpIntent(desired, ampIntentCreate, []ampPatchItem{{Kind: ampKindCluster, Name: "p/a", Spec: map[string]int{}}})
	if e, ok := err.(*ycpError); !ok || e.StatusCode != http.StatusConflict {
		t.Errorf("duplicate create: %v", err)
	}
	_, err = applyAmpIntent(desired, ampIntentUpdate, []ampPatchItem{{Kind: ampKindBranch, Name: "p/a/missing", Spec: map[string]int{}}})
	if !isYcpNotFound(err) {
		t.Errorf("update of a missing resource: %v", err)
	}

	// An update merges top-level keys and replaces nested maps whole.
	desired, err = applyAmpIntent(desired, ampIntentUpdate, []ampPatchItem{{Kind: ampKindEndpoint, Name: "p/a/main/primary",
		Spec: map[string]interface{}{"resources": map[string]string{"cpu": "4"}}}})
	if err != nil {
		t.Fatal(err)
	}
	ep, _ := findAmpDesired(desired, ampKindEndpoint, "p/a/main/primary")
	if string(ep.Spec) != `{"resources":{"cpu":"4"},"role":"read_write"}` {
		t.Errorf("merged spec = %s", ep.Spec)
	}

	// A delete cascades by path and is a no-op for a missing resource.
	desired, _ = applyAmpIntent(desired, ampIntentDelete, []ampPatchItem{{Kind: ampKindBranch, Name: "p/a/dev"}})
	desired, _ = applyAmpIntent(desired, ampIntentDelete, []ampPatchItem{{Kind: ampKindBranch, Name: "p/a/dev"}})
	if got := strings.Join(desiredNames(desired), ","); got != "cluster:other-pool/legacy,cluster:p/a,endpoint:p/a/main/primary,cluster:p/ab" {
		t.Errorf("after deleting the branch: %s", got)
	}
	desired, _ = applyAmpIntent(desired, ampIntentDelete, []ampPatchItem{{Kind: ampKindCluster, Name: "p/a"}})
	desired, _ = applyAmpIntent(desired, ampIntentDelete, []ampPatchItem{{Kind: ampKindCluster, Name: "p/ab"}})
	if got := strings.Join(desiredNames(desired), ","); got != "cluster:other-pool/legacy" {
		t.Errorf("after deleting both clusters: %s", got)
	}
}

func TestByocScopeApplySerializesConcurrentWriters(t *testing.T) {
	fake := newFakeYcp()
	fake.addByocEnv("env", "READY")
	fake.addByocPool("env", "pool")
	client := newTestYcpClient(t, fake.ServeHTTP)
	scope := newAmpScope(client, testAccountID, "env", "pool")

	var wg sync.WaitGroup
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	for _, name := range names {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			items := []ampPatchItem{{Kind: ampKindCluster, Name: ampClusterName(scope.pool(), name), Spec: map[string]int{"pg_version": 18}}}
			if err := scope.apply(context.Background(), "", ampIntentCreate, items); err != nil {
				t.Error(err)
			}
		}(name)
	}
	wg.Wait()

	for _, name := range names {
		if _, ok := findAmpDesired(fake.byoc["env"].desired, ampKindCluster, ampClusterName(scope.pool(), name)); !ok {
			t.Errorf("cluster %s was lost to a concurrent write", name)
		}
	}
}

func TestByocScopeCreateRequiresTheStoragePool(t *testing.T) {
	fake := newFakeYcp()
	fake.addByocEnv("env", "READY")
	scope := newAmpScope(newTestYcpClient(t, fake.ServeHTTP), testAccountID, "env", "payments")
	err := scope.apply(context.Background(), "", ampIntentCreate, []ampPatchItem{{Kind: ampKindCluster, Name: "payments/a", Spec: map[string]int{}}})
	if !isYcpNotFound(err) || !strings.Contains(err.Error(), "ybm_amp_byoc_storage_pool") {
		t.Fatalf("err = %v", err)
	}
}

func TestAmpForksAndDependents(t *testing.T) {
	branch := func(name, parent string) ampResource {
		return ampResource{Kind: ampKindBranch, Name: name, Spec: mustMarshal(ampBranchSpec{ParentBranchID: parent})}
	}
	env := ampEnvironmentResources{
		Desired: []ampResource{
			{Kind: ampKindCluster, Name: "p/c"},
			branch("p/c/main", ""),
			{Kind: ampKindEndpoint, Name: "p/c/main/primary"},
			branch("p/c/dev", ""),
			{Kind: ampKindEndpoint, Name: "p/c/dev/rw"},
			branch("p/c/feature", fakeID("p/c/dev")),
			branch("p/c/hotfix", fakeID("p/c/feature")),
			branch("p/c/other", fakeID("p/c/main")),
			{Kind: ampKindCluster, Name: "p/cd"},
		},
	}
	for _, r := range env.Desired {
		env.Observed = append(env.Observed, ampObserved{Kind: r.Kind, ID: r.Kind + "/" + r.Name, Attrs: map[string]string{"id": fakeID(r.Name)}})
	}

	forks := ampForks(env, "p/c", "p/c/dev")
	if got := strings.Join(forks, ","); got != "p/c/feature,p/c/hotfix" {
		t.Errorf("forks = %s", got)
	}
	got := ampDependents(env, append([]string{"p/c/dev"}, forks...), map[string]bool{"branch p/c/dev": true})
	if strings.Join(got, ",") != "branch p/c/feature,branch p/c/hotfix,endpoint p/c/dev/rw" {
		t.Errorf("branch dependents = %v", got)
	}
	owned := map[string]bool{"cluster p/c": true, "branch p/c/main": true, "endpoint p/c/main/primary": true}
	got = ampDependents(env, []string{"p/c"}, owned)
	if strings.Join(got, ",") != "branch p/c/dev,branch p/c/feature,branch p/c/hotfix,branch p/c/other,endpoint p/c/dev/rw" {
		t.Errorf("cluster dependents = %v", got)
	}
}

// desiredWrites returns the bodies of the desired-state replaces the fake received.
func desiredWrites(fake *fakeYcp) []map[string]interface{} {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	var writes []map[string]interface{}
	for i, req := range fake.requests {
		if strings.HasPrefix(req, http.MethodPost+" ") && strings.HasSuffix(req, "/desired") {
			writes = append(writes, fake.bodies[i])
		}
	}
	return writes
}

func consoleCluster(name string) ampResource {
	return ampResource{Kind: ampKindCluster, Name: name, Spec: json.RawMessage(`{"pg_version":18}`), Generation: 1}
}

func TestByocDesiredWriteIsRedoneAfterAnotherWriter(t *testing.T) {
	fastByocConflictRetries(t)
	fake := newFakeYcp()
	fake.addByocEnv("env", "READY")
	fake.addByocPool("env", "pool")
	// The console declares a cluster between the provider's first read and its write.
	reads := 0
	fake.afterDesiredRead = func(f *fakeYcp, env string) {
		if reads++; reads == 1 {
			f.byoc[env].desired = append(f.byoc[env].desired, consoleCluster("pool/console"))
		}
	}
	scope := newAmpScope(newTestYcpClient(t, fake.ServeHTTP), testAccountID, "env", "pool")
	items := []ampPatchItem{{Kind: ampKindCluster, Name: "pool/orders", Spec: map[string]int{"pg_version": 18}}}
	if err := scope.apply(context.Background(), "", ampIntentCreate, items); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"pool/console", "pool/orders"} {
		if _, ok := findAmpDesired(fake.byoc["env"].desired, ampKindCluster, name); !ok {
			t.Errorf("cluster %s was lost", name)
		}
	}
	writes := desiredWrites(fake)
	if len(writes) != 2 {
		t.Fatalf("writes = %d, want the refused one and its redo", len(writes))
	}
	first, _ := writes[0]["expected_version"].(string)
	second, _ := writes[1]["expected_version"].(string)
	if first == "" || second == "" || first == second {
		t.Errorf("expected_version = %q then %q, want the version of each read", first, second)
	}
}

func TestByocDesiredWriteGivesUpWhenTheStateKeepsChanging(t *testing.T) {
	fastByocConflictRetries(t)
	fake := newFakeYcp()
	fake.addByocEnv("env", "READY")
	fake.addByocPool("env", "pool")
	// Another client writes after every read.
	reads := 0
	fake.afterDesiredRead = func(f *fakeYcp, env string) {
		reads++
		f.byoc[env].desired = append(f.byoc[env].desired, consoleCluster("pool/console-"+strings.Repeat("x", reads)))
	}
	scope := newAmpScope(newTestYcpClient(t, fake.ServeHTTP), testAccountID, "env", "pool")
	items := []ampPatchItem{{Kind: ampKindCluster, Name: "pool/orders", Spec: map[string]int{"pg_version": 18}}}
	err := scope.apply(context.Background(), "", ampIntentCreate, items)
	if !isYcpConflict(err) || !strings.Contains(err.Error(), "kept changing") {
		t.Fatalf("err = %v", err)
	}

	if got := len(desiredWrites(fake)); got != byocDesiredConflictRetries+1 {
		t.Errorf("writes = %d, want %d", got, byocDesiredConflictRetries+1)
	}
	if _, ok := findAmpDesired(fake.byoc["env"].desired, ampKindCluster, "pool/orders"); ok {
		t.Error("a refused write was applied")
	}
	// Nothing the other client declared was dropped: the pool, and one cluster per read.
	if got := len(fake.byoc["env"].desired); got != 1+reads {
		t.Errorf("desired has %d resources, want %d: %v", got, 1+reads, desiredNames(fake.byoc["env"].desired))
	}
}

// A conflict the change itself reports, such as a create of what already exists, is not a refused
// write and is not retried.
func TestByocDesiredChangeConflictIsNotRetried(t *testing.T) {
	fastByocConflictRetries(t)
	fake := newFakeYcp()
	fake.addByocEnv("env", "READY")
	fake.addByocPool("env", "pool")
	scope := newAmpScope(newTestYcpClient(t, fake.ServeHTTP), testAccountID, "env", "pool")
	items := []ampPatchItem{{Kind: ampKindCluster, Name: "pool/orders", Spec: map[string]int{"pg_version": 18}}}
	if err := scope.apply(context.Background(), "", ampIntentCreate, items); err != nil {
		t.Fatal(err)
	}
	err := scope.apply(context.Background(), "", ampIntentCreate, items)
	if !isYcpConflict(err) || err.Error() != "HTTP 409: cluster pool/orders already exists" {
		t.Fatalf("err = %v, want the change's own error", err)
	}
	if got := len(desiredWrites(fake)); got != 1 {
		t.Errorf("writes = %d, want only the first create", got)
	}
}

// Without force_destroy a delete is refused while the cluster or branch has dependents. Another
// client may declare one after the provider's snapshot, or between its read and its write, which
// refuses the write and redoes it. The check is made on the state each write is applied to, so the
// delete is refused and nothing the other client declared is deleted.
func TestByocDeleteChecksDependentsOnTheStateItWrites(t *testing.T) {
	fastByocConflictRetries(t)
	ctx := context.Background()
	endpoint := func(name string) ampResource {
		return ampResource{Kind: ampKindEndpoint, Name: name, Spec: json.RawMessage(`{"role":"read_only"}`), Generation: 1}
	}
	fork := ampResource{Kind: ampKindBranch, Name: "pool/orders/feature",
		Spec: json.RawMessage(`{"parent_branch_id":"` + fakeID("pool/orders/dev") + `"}`), Generation: 1}
	deleteCluster := func(scope ampScope) error { return deleteAmpCluster(ctx, scope, "", "orders", false) }
	deleteBranch := func(scope ampScope) error { return deleteAmpBranch(ctx, scope, "orders", "dev", false) }
	cases := []struct {
		name     string
		delete   func(ampScope) error
		declared ampResource
		kept     ampResource
	}{
		{"cluster with a new endpoint", deleteCluster, endpoint("pool/orders/main/console"), ampResource{Kind: ampKindCluster, Name: "pool/orders"}},
		{"cluster with a new branch", deleteCluster, ampResource{Kind: ampKindBranch, Name: "pool/orders/console", Generation: 1}, ampResource{Kind: ampKindCluster, Name: "pool/orders"}},
		{"branch with a new endpoint", deleteBranch, endpoint("pool/orders/dev/console"), ampResource{Kind: ampKindBranch, Name: "pool/orders/dev", Generation: 1}},
		{"branch with a new fork", deleteBranch, fork, ampResource{Kind: ampKindBranch, Name: "pool/orders/dev", Generation: 1}},
	}
	// The delete reads the desired state for its snapshot, then again for each write.
	for afterRead, when := range map[int]string{1: "after the snapshot", 2: "between the read and the write"} {
		for _, tc := range cases {
			afterRead, tc := afterRead, tc
			t.Run(tc.name+" "+when, func(t *testing.T) {
				fake := newFakeYcp()
				fake.addByocEnv("env", "READY")
				fake.addByocPool("env", "pool")
				fake.byoc["env"].desired = append(fake.byoc["env"].desired,
					consoleCluster("pool/orders"), ampResource{Kind: ampKindBranch, Name: "pool/orders/main", Generation: 1})
				if tc.kept.Kind == ampKindBranch {
					fake.byoc["env"].desired = append(fake.byoc["env"].desired, tc.kept)
				}
				reads := 0
				fake.afterDesiredRead = func(f *fakeYcp, env string) {
					if reads++; reads == afterRead {
						f.byoc[env].desired = append(f.byoc[env].desired, tc.declared)
					}
				}
				scope := newAmpScope(newTestYcpClient(t, fake.ServeHTTP), testAccountID, "env", "pool")
				err := tc.delete(scope)
				if err == nil || !strings.Contains(err.Error(), "still has "+tc.declared.Kind+" "+tc.declared.Name) {
					t.Fatalf("err = %v, want the delete refused for %s", err, tc.declared.Name)
				}
				for _, r := range []ampResource{tc.declared, tc.kept} {
					if _, ok := findAmpDesired(fake.byoc["env"].desired, r.Kind, r.Name); !ok {
						t.Errorf("%s %s was deleted: %v", r.Kind, r.Name, desiredNames(fake.byoc["env"].desired))
					}
				}
				// Only a write between the read and the write is sent and refused; neither is applied.
				if got := len(desiredWrites(fake)); got != afterRead-1 {
					t.Errorf("writes = %d, want %d", got, afterRead-1)
				}
			})
		}
	}

	// What another client declares elsewhere does not stop the delete: it is redone and keeps it.
	fake := newFakeYcp()
	fake.addByocEnv("env", "READY")
	fake.addByocPool("env", "pool")
	fake.byoc["env"].desired = append(fake.byoc["env"].desired,
		consoleCluster("pool/orders"), ampResource{Kind: ampKindBranch, Name: "pool/orders/main", Generation: 1})
	reads := 0
	fake.afterDesiredRead = func(f *fakeYcp, env string) {
		if reads++; reads == 2 {
			f.byoc[env].desired = append(f.byoc[env].desired, consoleCluster("pool/console"))
		}
	}
	if err := deleteCluster(newAmpScope(newTestYcpClient(t, fake.ServeHTTP), testAccountID, "env", "pool")); err != nil {
		t.Fatal(err)
	}
	desired := fake.byoc["env"].desired
	_, console := findAmpDesired(desired, ampKindCluster, "pool/console")
	if len(desired) != 2 || !console {
		t.Errorf("desired = %v, want the pool and the other client's cluster", desiredNames(desired))
	}
}

// A YCP without optimistic concurrency returns no version and rejects the field, so none is sent.
func TestByocDesiredWriteWithoutAVersion(t *testing.T) {
	fake := newFakeYcp()
	fake.noVersions = true
	fake.addByocEnv("env", "READY")
	fake.addByocPool("env", "pool")
	scope := newAmpScope(newTestYcpClient(t, fake.ServeHTTP), testAccountID, "env", "pool")
	items := []ampPatchItem{{Kind: ampKindCluster, Name: "pool/orders", Spec: map[string]int{"pg_version": 18}}}
	if err := scope.apply(context.Background(), "", ampIntentCreate, items); err != nil {
		t.Fatal(err)
	}
	writes := desiredWrites(fake)
	if len(writes) != 1 {
		t.Fatalf("writes = %d", len(writes))
	}
	if _, sent := writes[0]["expected_version"]; sent {
		t.Errorf("expected_version was sent to a YCP that returned no version: %v", writes[0])
	}
}

// Writers the provider's own lock does not cover, such as the console or another workspace, race
// the provider's resources for real here. Each side redoes a refused write, and neither loses any.
func TestByocDesiredWritersOutsideTheProviderLoseNothing(t *testing.T) {
	fastByocConflictRetries(t)
	fake := newFakeYcp()
	fake.addByocEnv("env", "READY")
	fake.addByocPool("env", "pool")
	client := newTestYcpClient(t, fake.ServeHTTP)
	scope := newAmpScope(client, testAccountID, "env", "pool")
	ctx := context.Background()

	var wg sync.WaitGroup
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	for _, name := range names {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			items := []ampPatchItem{{Kind: ampKindCluster, Name: ampClusterName(scope.pool(), name), Spec: map[string]int{"pg_version": 18}}}
			if err := scope.apply(ctx, "", ampIntentCreate, items); err != nil {
				t.Error(err)
			}
		}(name)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for _, name := range names {
			for {
				current, err := readByocDesired(ctx, client, testAccountID, "env")
				if err != nil {
					t.Error(err)
					return
				}
				err = setByocDesired(ctx, client, testAccountID, "env", append(current.Resources, consoleCluster("pool/console-"+name)), current.Version)
				if isYcpConflict(err) {
					continue
				}
				if err != nil {
					t.Error(err)
					return
				}
				break
			}
		}
	}()
	wg.Wait()

	for _, name := range names {
		for _, cluster := range []string{"pool/" + name, "pool/console-" + name} {
			if _, ok := findAmpDesired(fake.byoc["env"].desired, ampKindCluster, cluster); !ok {
				t.Errorf("cluster %s was lost to a concurrent write", cluster)
			}
		}
	}
}
