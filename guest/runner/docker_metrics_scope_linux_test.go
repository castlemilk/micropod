package main

import (
	"fmt"
	"reflect"
	"testing"
)

// Skips are counted per reason and, where the store left out has a scope,
// per scope too: a tool's own store scope wins over the plan's, a skip with
// no scope is only in the total, and past maxSkipScopes scopes the rest share
// otherSkipScope.
func TestCacheSkipsAreCountedByScope(t *testing.T) {
	var m cacheMetrics
	m.recordPlan(&cachePlan{Scope: "cf-a", Tools: map[string]cacheToolState{
		"gobuild": {Mode: "skipped", Reason: skipNoStore},
		"gomod":   {Mode: "skipped", Reason: skipNoStore, Scope: cacheL0GlobalScope},
		"pip":     {Mode: "skipped", Reason: skipNotSelected},
		"npm":     {Mode: "env"},
	}})
	m.recordPlan(&cachePlan{Reason: planNoScope})
	m.recordPlan(&cachePlan{Scope: "cf-b", Reason: planPolicyOff})
	plan := &cachePlan{Scope: "cf-a", Stores: []cacheStoreRef{{Kind: "gobuild"}, {Kind: "gomod", Scope: cacheL0GlobalScope}}}
	m.skip(plan.storeScope("gobuild"), "gobuild", skipBusyExclusive)
	m.skip(plan.storeScope("gomod"), "gomod", skipStoreFailed)
	m.skip(plan.storeScope("cargo"), "cargo", skipStoreFailed)
	m.skip("", "", skipNoCacheDisk)

	snap := m.snapshot()
	wantTotal := map[string]uint64{skipNoStore: 2, planNoScope: 1, planPolicyOff: 1, skipBusyExclusive: 1, skipStoreFailed: 2, skipNoCacheDisk: 1}
	if got := snap["cache_skip"]; !reflect.DeepEqual(got, wantTotal) {
		t.Fatalf("cache_skip %v, want %v", got, wantTotal)
	}
	wantScope := map[string]map[string]uint64{
		"cf-a":             {skipNoStore: 1, skipBusyExclusive: 1, skipStoreFailed: 1},
		cacheL0GlobalScope: {skipNoStore: 1, skipStoreFailed: 1},
		"cf-b":             {planPolicyOff: 1},
	}
	if got := snap["cache_skip_by_scope"]; !reflect.DeepEqual(got, wantScope) {
		t.Fatalf("cache_skip_by_scope %v, want %v", got, wantScope)
	}
	if got := snap["cache_attach"]; !reflect.DeepEqual(got, map[string]uint64{"npm": 1}) {
		t.Fatalf("cache_attach %v", got)
	}
	// The same skips by scope and by tool kind; a plan-level skip names no
	// tool and counts under planSkipKind.
	wantKind := map[string]map[string]map[string]uint64{
		"cf-a":             {"gobuild": {skipNoStore: 1, skipBusyExclusive: 1}, "cargo": {skipStoreFailed: 1}},
		cacheL0GlobalScope: {"gomod": {skipNoStore: 1, skipStoreFailed: 1}},
		"cf-b":             {planSkipKind: {planPolicyOff: 1}},
	}
	if got := snap["cache_skip_by_scope_kind"]; !reflect.DeepEqual(got, wantKind) {
		t.Fatalf("cache_skip_by_scope_kind %v, want %v", got, wantKind)
	}

	// The snapshot is a copy.
	snap["cache_skip_by_scope"].(map[string]map[string]uint64)["cf-a"][skipNoStore] = 99
	if m.skipsByScope["cf-a"][skipNoStore] != 1 {
		t.Fatal("the snapshot shares its maps with the counters")
	}

	var many cacheMetrics
	for i := range maxSkipScopes + 5 {
		many.skip(fmt.Sprintf("s%d", i), "npm", skipNoStore)
	}
	many.skip("s0", "npm", skipNoStore)
	byScope := many.snapshot()["cache_skip_by_scope"].(map[string]map[string]uint64)
	if len(byScope) != maxSkipScopes+1 || byScope[otherSkipScope][skipNoStore] != 5 || byScope["s0"][skipNoStore] != 2 {
		t.Fatalf("%d scopes, other %v, s0 %v", len(byScope), byScope[otherSkipScope], byScope["s0"])
	}
}

// A start's attaches are counted by the store's scope, its kind and how the
// start reached it; a store with no scope is not counted.
func TestCacheAttachesAreCountedByScopeAndKind(t *testing.T) {
	var m cacheMetrics
	m.attached("cf-a", "gobuild", accessReadWrite)
	m.attached("cf-a", "gobuild", accessReadWrite)
	m.attached("cf-a", "gobuild", accessCopyOnWrite)
	m.attached(cacheL0GlobalScope, "gomod", accessReadOnly)
	m.attached("", "npm", accessReadWrite)
	snap := m.snapshot()
	want := map[string]map[string]map[string]uint64{
		"cf-a":             {"gobuild": {accessReadWrite: 2, accessCopyOnWrite: 1}},
		cacheL0GlobalScope: {"gomod": {accessReadOnly: 1}},
	}
	got := snap["cache_attach_by_scope"].(map[string]map[string]map[string]uint64)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cache_attach_by_scope %v, want %v", got, want)
	}
	got["cf-a"]["gobuild"][accessReadWrite] = 99
	if m.attachByScope["cf-a"]["gobuild"][accessReadWrite] != 2 {
		t.Fatal("the snapshot shares its maps with the counters")
	}
}
