package main

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"sync"
	"testing"
	"testing/fstest"
)

func onDemandBuiltinCatalog(t testing.TB) *AppCatalog {
	t.Helper()
	c := NewAppCatalog()
	if n, err := c.LoadFromFSOnDemand(integrationsCatalogEmbeddedFS); err != nil || n == 0 {
		t.Fatalf("on-demand load: n=%d err=%v", n, err)
	}
	return c
}

func eagerBuiltinCatalog(t testing.TB) *AppCatalog {
	t.Helper()
	c := NewAppCatalog()
	if n, err := c.LoadFromFS(integrationsCatalogEmbeddedFS); err != nil || n == 0 {
		t.Fatalf("eager load: n=%d err=%v", n, err)
	}
	return c
}

func summariesBySlug(list []AppSummary) map[string]AppSummary {
	out := map[string]AppSummary{}
	for _, s := range list {
		out[s.Slug] = s
	}
	return out
}

// List sorts by name only, so entries sharing a name come back in any order.
// Group views are compared with members in slug order for the same reason.
func normalizedGroups(groups []GroupSummary) []GroupSummary {
	for i := range groups {
		members := groups[i].Members
		sort.Slice(members, func(a, b int) bool { return members[a].Slug < members[b].Slug })
	}
	sort.Slice(groups, func(a, b int) bool { return groups[a].ID < groups[b].ID })
	return groups
}

// Every definition Get returns is the one a direct parse of its file gives.
func TestOnDemandCatalogGetMatchesDirectParse(t *testing.T) {
	c := onDemandBuiltinCatalog(t)
	files, err := fs.ReadDir(integrationsCatalogEmbeddedFS, ".")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, file := range files {
		data, err := fs.ReadFile(integrationsCatalogEmbeddedFS, file.Name())
		if err != nil {
			t.Fatal(err)
		}
		var want AppTemplate
		if err := json.Unmarshal(data, &want); err != nil || want.Slug == "" {
			continue // skipped by both loaders
		}
		got := c.Get(want.Slug)
		if got == nil {
			t.Fatalf("Get(%q) = nil for %s", want.Slug, file.Name())
		}
		if !reflect.DeepEqual(*got, want) {
			t.Fatalf("Get(%q) differs from a direct parse of %s", want.Slug, file.Name())
		}
		checked++
	}
	if checked != c.Count() || checked < 500 {
		t.Fatalf("checked %d definitions, catalog counts %d", checked, c.Count())
	}
	if c.Get("no-such-integration") != nil {
		t.Fatal("unknown slug returned a definition")
	}
}

// The list, search and group views are the ones the whole-catalog loader gives.
func TestOnDemandCatalogViewsMatchEagerCatalog(t *testing.T) {
	lazy, eager := onDemandBuiltinCatalog(t), eagerBuiltinCatalog(t)

	if lazy.Count() != eager.Count() {
		t.Fatalf("Count: on-demand %d, eager %d", lazy.Count(), eager.Count())
	}
	if got, want := summariesBySlug(lazy.List()), summariesBySlug(eager.List()); !reflect.DeepEqual(got, want) {
		for slug, w := range want {
			if !reflect.DeepEqual(got[slug], w) {
				t.Fatalf("List differs for %q:\n on-demand %#v\n eager     %#v", slug, got[slug], w)
			}
		}
		t.Fatalf("List differs: on-demand %d entries, eager %d", len(got), len(want))
	}
	names := func(list []AppSummary) []string {
		out := make([]string, len(list))
		for i, s := range list {
			out[i] = s.Name
		}
		return out
	}
	if !reflect.DeepEqual(names(lazy.List()), names(eager.List())) {
		t.Fatal("List order differs")
	}
	if got, want := summariesBySlug(lazy.ListUngrouped()), summariesBySlug(eager.ListUngrouped()); !reflect.DeepEqual(got, want) {
		t.Fatalf("ListUngrouped differs: on-demand %d, eager %d", len(got), len(want))
	}
	for _, query := range []string{"", "google", "MAIL", "payments", "zzz-nothing"} {
		if got, want := summariesBySlug(lazy.Search(query)), summariesBySlug(eager.Search(query)); !reflect.DeepEqual(got, want) {
			t.Fatalf("Search(%q) differs: on-demand %d, eager %d", query, len(got), len(want))
		}
	}
	lazyGroups, eagerGroups := normalizedGroups(lazy.ListGroups()), normalizedGroups(eager.ListGroups())
	if len(eagerGroups) == 0 || !reflect.DeepEqual(lazyGroups, eagerGroups) {
		t.Fatalf("ListGroups differs:\n on-demand %#v\n eager     %#v", lazyGroups, eagerGroups)
	}
	for _, group := range eagerGroups {
		got, want := lazy.GetGroup(group.ID), eager.GetGroup(group.ID)
		if got == nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("GetGroup(%q) differs", group.ID)
		}
	}
	if got, want := len(lazy.RuntimeApps()), len(eager.RuntimeApps()); got != want || got == 0 {
		t.Fatalf("RuntimeApps: on-demand %d, eager %d", got, want)
	}
	if !reflect.DeepEqual(lazy.RuntimeApps(), eager.RuntimeApps()) {
		t.Fatal("RuntimeApps definitions differ")
	}
	// None of the views above parsed a definition.
	if parses := lazy.cache.parses.Load(); parses != 0 {
		t.Fatalf("list, search and group views parsed %d definitions", parses)
	}
}

// The provider lookups run on every agent start and settings page. They must
// answer from the entries kept whole.
func TestProviderLookupsParseNoDefinitions(t *testing.T) {
	lazy, eager := onDemandBuiltinCatalog(t), eagerBuiltinCatalog(t)
	onDemand, whole := newTestServer(t), newTestServer(t)
	onDemand.catalog, whole.catalog = lazy, eager

	if got, want := onDemand.runtimeCatalogForRole(""), whole.runtimeCatalogForRole(""); len(want) == 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("runtimeCatalogForRole: on-demand %d entries, eager %d", len(got), len(want))
	}
	if got, want := onDemand.runtimeCatalogForRole("llm"), whole.runtimeCatalogForRole("llm"); !reflect.DeepEqual(got, want) {
		t.Fatalf("runtimeCatalogForRole(llm) differs: %d vs %d", len(got), len(want))
	}
	for _, app := range eager.RuntimeApps() {
		key := app.Runtime.ProviderKey
		if !reflect.DeepEqual(onDemand.realtimeCatalogForProvider(key), whole.realtimeCatalogForProvider(key)) {
			t.Fatalf("realtimeCatalogForProvider(%q) differs", key)
		}
		if !reflect.DeepEqual(onDemand.serviceTiersForProvider(key), whole.serviceTiersForProvider(key)) {
			t.Fatalf("serviceTiersForProvider(%q) differs", key)
		}
		if !reflect.DeepEqual(onDemand.modelPolicyForProvider(key), whole.modelPolicyForProvider(key)) {
			t.Fatalf("modelPolicyForProvider(%q) differs", key)
		}
	}
	if parses := lazy.cache.parses.Load(); parses != 0 {
		t.Fatalf("provider lookups parsed %d definitions", parses)
	}
}

// Reading every definition must not rebuild the whole catalog in memory.
func TestOnDemandCatalogCacheStaysWithinItsLimit(t *testing.T) {
	c := onDemandBuiltinCatalog(t)
	largest := 0
	files, _ := fs.ReadDir(integrationsCatalogEmbeddedFS, ".")
	for _, file := range files {
		if info, err := file.Info(); err == nil && int(info.Size()) > largest {
			largest = int(info.Size())
		}
	}
	if largest >= catalogDefinitionCacheBytes {
		t.Fatalf("largest definition (%d bytes) no longer fits the cache", largest)
	}

	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for _, summary := range c.List() {
		if c.Get(summary.Slug) == nil {
			t.Fatalf("Get(%q) = nil", summary.Slug)
		}
	}
	var after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&after)

	cache := c.cache
	cache.mu.Lock()
	used, peak, kept := cache.used, cache.peakUse, cache.order.Len()
	cache.mu.Unlock()
	if used > catalogDefinitionCacheBytes || peak > catalogDefinitionCacheBytes {
		t.Fatalf("cache holds %d bytes (peak %d), limit %d", used, peak, catalogDefinitionCacheBytes)
	}
	if kept == 0 || kept >= c.Count() {
		t.Fatalf("cache kept %d of %d definitions", kept, c.Count())
	}
	// Parsed definitions take a few times their source size. The whole
	// catalog is about 45 MB; the cache must stay far below that.
	grown := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	if grown > 20<<20 {
		t.Fatalf("live heap grew by %d MB after reading every definition", grown>>20)
	}
	t.Logf("cache: %d definitions, %d KB of source; live heap grew %d KB", kept, used>>10, grown>>10)

	// A cached definition is served without another parse.
	last := c.List()[0].Slug
	c.Get(last)
	parses := cache.parses.Load()
	c.Get(last)
	if cache.parses.Load() != parses {
		t.Fatal("a cached definition was parsed again")
	}
}

func catalogFile(slug, name string, extra map[string]any) *fstest.MapFile {
	doc := map[string]any{"slug": slug, "name": name, "auth": map[string]any{"types": []string{"api_key"}},
		"tools": []map[string]any{{"name": "t1", "description": "d", "method": "GET", "path": "/x"}}}
	for key, value := range extra {
		doc[key] = value
	}
	data, _ := json.Marshal(doc)
	return &fstest.MapFile{Data: data}
}

// Entries added with Register keep working, and replace an indexed entry.
func TestOnDemandCatalogRegisterOverridesAnIndexedEntry(t *testing.T) {
	c := NewAppCatalog()
	files := fstest.MapFS{"alpha.json": catalogFile("alpha", "Alpha", nil), "beta.json": catalogFile("beta", "Beta", nil)}
	if n, err := c.LoadFromFSOnDemand(files); err != nil || n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if got := c.Get("alpha"); got == nil || got.Name != "Alpha" || len(got.Tools) != 1 {
		t.Fatalf("indexed alpha=%#v", got)
	}
	c.Register(&AppTemplate{Slug: "alpha", Name: "Alpha replaced"})
	c.Register(&AppTemplate{Slug: "gamma", Name: "Gamma"})
	if got := c.Get("alpha"); got == nil || got.Name != "Alpha replaced" {
		t.Fatalf("registered alpha=%#v", got)
	}
	if c.Get("gamma") == nil || c.Count() != 3 {
		t.Fatalf("count=%d gamma=%v", c.Count(), c.Get("gamma"))
	}
	list := summariesBySlug(c.List())
	if len(list) != 3 || list["alpha"].Name != "Alpha replaced" || list["alpha"].ToolCount != 0 || list["beta"].ToolCount != 1 {
		t.Fatalf("list=%#v", list)
	}
}

// A file that is missing or broken when Get reads it is an unknown slug, not
// a crash, and the rest of the catalog keeps working.
func TestOnDemandCatalogMissingOrInvalidDefinitionIsNil(t *testing.T) {
	files := fstest.MapFS{
		"good.json":    catalogFile("good", "Good", nil),
		"gone.json":    catalogFile("gone", "Gone", nil),
		"badtool.json": &fstest.MapFile{Data: []byte(`{"slug":"badtool","name":"Bad","tools":[{"name":42}]}`)},
		"notjson.json": &fstest.MapFile{Data: []byte(`{"slug":`)},
		"noslug.json":  &fstest.MapFile{Data: []byte(`{"name":"No slug"}`)},
		"readme.txt":   &fstest.MapFile{Data: []byte("ignored")},
	}
	c := NewAppCatalog()
	if n, err := c.LoadFromFSOnDemand(files); err != nil || n != 3 {
		t.Fatalf("indexed %d entries, err=%v", n, err)
	}
	delete(files, "gone.json")
	if c.Get("gone") != nil {
		t.Fatal("a definition whose file is gone was returned")
	}
	if c.Get("badtool") != nil {
		t.Fatal("a definition that does not parse was returned")
	}
	if got := c.Get("good"); got == nil || got.Slug != "good" {
		t.Fatalf("good=%#v", got)
	}
}

// replaceWith moves the index, source and cache together, and a reload that
// loads a directory goes back to holding every definition.
func TestOnDemandCatalogReloadSwapsEverything(t *testing.T) {
	running := NewAppCatalog()
	first := fstest.MapFS{"alpha.json": catalogFile("alpha", "Alpha one", nil)}
	if _, err := running.LoadFromFSOnDemand(first); err != nil {
		t.Fatal(err)
	}
	if running.Get("alpha").Name != "Alpha one" {
		t.Fatal("first load")
	}

	next := NewAppCatalog()
	second := fstest.MapFS{"alpha.json": catalogFile("alpha", "Alpha two", nil), "beta.json": catalogFile("beta", "Beta", nil)}
	if _, err := next.LoadFromFSOnDemand(second); err != nil {
		t.Fatal(err)
	}
	running.replaceWith(next)
	if got := running.Get("alpha"); got == nil || got.Name != "Alpha two" {
		t.Fatalf("after reload alpha=%#v: a definition cached from the old source answered", got)
	}
	if running.Count() != 2 || running.Get("beta") == nil {
		t.Fatalf("after reload count=%d", running.Count())
	}

	// The built-in copy is what an install without a directory reloads from.
	fresh := NewAppCatalog()
	source, err := loadCatalog(fresh, "")
	if err != nil || source != "embedded (binary)" || fresh.index == nil || fresh.Count() < 500 {
		t.Fatalf("loadCatalog: source=%q err=%v count=%d", source, err, fresh.Count())
	}
	if len(fresh.apps) >= fresh.Count()/2 {
		t.Fatalf("built-in reload kept %d of %d definitions whole", len(fresh.apps), fresh.Count())
	}

	// A directory still loads whole, as before.
	dir := t.TempDir()
	writeCatalogFixture(t, dir, "delta", "Delta")
	eager := NewAppCatalog()
	if err := eager.LoadFromDir(dir); err != nil {
		t.Fatal(err)
	}
	running.replaceWith(eager)
	if running.index != nil || running.source != nil || running.Count() != 1 || running.Get("delta") == nil || running.Get("alpha") != nil {
		t.Fatalf("directory reload left on-demand state: count=%d", running.Count())
	}
}

// Get, List, the group views and a reload run together safely (go test -race).
func TestOnDemandCatalogConcurrentUse(t *testing.T) {
	c := onDemandBuiltinCatalog(t)
	slugs := []string{}
	for _, summary := range c.List() {
		slugs = append(slugs, summary.Slug)
	}
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 150; i++ {
				slug := slugs[(worker*37+i*11)%len(slugs)]
				if app := c.Get(slug); app != nil && app.Slug != slug {
					t.Errorf("Get(%q) returned %q", slug, app.Slug)
				}
				switch i % 25 {
				case 0:
					c.List()
				case 5:
					c.ListGroups()
				case 10:
					c.Search("mail")
				case 15:
					c.RuntimeApps()
				}
			}
		}(worker)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 3; i++ {
			c.replaceWith(onDemandBuiltinCatalog(t))
		}
	}()
	wg.Wait()
	if c.Count() < 500 {
		t.Fatalf("count=%d after concurrent reloads", c.Count())
	}
}

// The gateway helper answers tools/list and most calls without the catalog:
// it must not load one until a tool reads it, and then only once.
func TestDeferredCatalogLoadsOnFirstUseOnly(t *testing.T) {
	loads := 0
	c := newDeferredCatalog(func() *AppCatalog {
		loads++
		loaded := NewAppCatalog()
		loaded.Register(&AppTemplate{Slug: "alpha", Name: "Alpha"})
		return loaded
	})
	if loads != 0 {
		t.Fatal("deferred catalog loaded before use")
	}
	if c.Get("alpha") == nil || c.Count() != 1 || len(c.List()) != 1 || c.GetGroup("none") != nil || len(c.ListGroups()) != 0 {
		t.Fatal("deferred catalog did not serve its entries")
	}
	if loads != 1 {
		t.Fatalf("loaded %d times", loads)
	}
}

// The single-integration helper reads one file and gets Get's answer.
func TestSubprocessSingleEntryMatchesCatalog(t *testing.T) {
	t.Setenv("APPS_DIR", "")
	t.Setenv("DATA_DIR", t.TempDir())
	c := onDemandBuiltinCatalog(t)
	for _, slug := range []string{c.List()[0].Slug, c.RuntimeApps()[0].Slug} {
		got := loadCatalogEntryForSubprocess(slug)
		if got == nil || !reflect.DeepEqual(got, c.Get(slug)) {
			t.Fatalf("single-entry load of %q differs from the catalog", slug)
		}
	}
	for _, slug := range []string{"no-such-integration", "", "../embed", `a\b`} {
		if loadCatalogEntryForSubprocess(slug) != nil {
			t.Fatalf("single-entry load of %q returned a definition", slug)
		}
	}
}

func writeCatalogFixture(t *testing.T, dir, slug, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, slug+".json"), catalogFile(slug, name, nil).Data, 0o644); err != nil {
		t.Fatal(err)
	}
}
