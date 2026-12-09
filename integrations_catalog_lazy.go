package main

import (
	"container/list"
	"encoding/json"
	"io/fs"
	"log"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// The catalog built into the binary is about 13 MB of JSON, nearly all of it
// tool definitions, and cost about 45 MB of live heap once parsed. A server
// uses a handful of integrations, and every helper process paid the full
// parse again. So for the built-in catalog only, the server keeps a small
// index (what List, Search and the group views return) and parses one
// definition when Get asks for it.
//
// Catalogs loaded from a directory (APPS_DIR, the dev checkout, a downloaded
// copy) are still read whole, exactly as before.

// catalogDefinitionCacheBytes bounds the definitions kept after Get, counted
// in bytes of source JSON. Without a bound the cache would grow back to the
// whole catalog.
const catalogDefinitionCacheBytes = 4 << 20

// catalogIndexEntry is what the catalog keeps for a definition it has not
// parsed: the file to read and the fields the list views need.
type catalogIndexEntry struct {
	File            string
	Summary         AppSummary
	HasAccountScope bool
	HasProjectScope bool
}

// catalogIndexDoc decodes only the index fields. Tools decode into empty
// structs: counted, never stored. Auth, mocks, explorer and UI components
// are skipped by the decoder.
type catalogIndexDoc struct {
	Slug        string   `json:"slug"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Logo        *string  `json:"logo"`
	Categories  []string `json:"categories"`
	Auth        struct {
		Types []string `json:"types"`
	} `json:"auth"`
	Tools    []struct{} `json:"tools"`
	Webhooks *struct {
		Events []AppWebhookEvent `json:"events"`
	} `json:"webhooks"`
	CredentialGroup *CredentialGroup `json:"credential_group"`
	Scopes          *struct {
		Account *struct{} `json:"account"`
		Project *struct{} `json:"project"`
	} `json:"scopes"`
	Kind    string    `json:"kind"`
	Runtime *struct{} `json:"runtime"`
}

func summarizeApp(app *AppTemplate) AppSummary {
	s := AppSummary{
		Slug:        app.Slug,
		Name:        app.Name,
		Description: app.Description,
		Logo:        app.Logo,
		Categories:  app.Categories,
		AuthTypes:   app.Auth.Types,
		ToolCount:   len(app.Tools),
		Kind:        app.Kind,
	}
	// Webhook capability comes from the app's webhooks config
	if app.Webhooks != nil && len(app.Webhooks.Events) > 0 {
		s.HasWebhooks = true
		s.WebhookEvents = app.Webhooks.Events
	}
	return s
}

// addGroupMemberLocked records slug as a member of its credential group. The
// first member seeds the group's metadata; discovery comes from the first
// member that declares it.
func (c *AppCatalog) addGroupMemberLocked(slug string, group *CredentialGroup) {
	if group == nil || group.ID == "" {
		return
	}
	g, ok := c.groups[group.ID]
	if !ok {
		g = &catalogGroup{Meta: *group}
		c.groups[group.ID] = g
	}
	if g.Meta.Discovery == nil && group.Discovery != nil {
		g.Meta.Discovery = group.Discovery
	}
	g.Members = append(g.Members, slug)
}

// LoadFromFSOnDemand is LoadFromFS without keeping every definition: it reads
// each file once to build the index, then parses a definition only when Get
// asks for it. Entries with a runtime block (the LLM and other agent-runtime
// providers, a few dozen kilobytes in all) are kept whole, because the
// provider lists read their full definitions on every call.
//
// Returns the count of entries, like LoadFromFS.
func (c *AppCatalog) LoadFromFSOnDemand(fsys fs.FS) (int, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return 0, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.apps = make(map[string]*AppTemplate)
	c.groups = make(map[string]*catalogGroup)
	c.index = make(map[string]*catalogIndexEntry)
	c.source = fsys
	c.cache = newCatalogDefinitionCache(catalogDefinitionCacheBytes)

	count := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			log.Printf("[CATALOG] skipped %s: %v", name, err)
			continue
		}
		var doc catalogIndexDoc
		if err := json.Unmarshal(data, &doc); err != nil {
			log.Printf("[CATALOG] skipped %s: invalid JSON: %v", name, err)
			continue
		}
		if doc.Slug == "" {
			log.Printf("[CATALOG] skipped %s: no slug", name)
			continue
		}
		// A later file with the same slug replaces an earlier one, as in
		// LoadFromFS.
		delete(c.apps, doc.Slug)
		delete(c.index, doc.Slug)
		if doc.Runtime != nil {
			var app AppTemplate
			if err := json.Unmarshal(data, &app); err != nil {
				log.Printf("[CATALOG] skipped %s: invalid JSON: %v", name, err)
				continue
			}
			c.apps[app.Slug] = &app
		} else {
			entry := &catalogIndexEntry{File: name, Summary: AppSummary{
				Slug:        doc.Slug,
				Name:        doc.Name,
				Description: doc.Description,
				Logo:        doc.Logo,
				Categories:  doc.Categories,
				AuthTypes:   doc.Auth.Types,
				ToolCount:   len(doc.Tools),
				Kind:        doc.Kind,
			}}
			if doc.Webhooks != nil && len(doc.Webhooks.Events) > 0 {
				entry.Summary.HasWebhooks = true
				entry.Summary.WebhookEvents = doc.Webhooks.Events
			}
			if doc.Scopes != nil {
				entry.HasAccountScope = doc.Scopes.Account != nil
				entry.HasProjectScope = doc.Scopes.Project != nil
			}
			c.index[doc.Slug] = entry
		}
		count++
		c.addGroupMemberLocked(doc.Slug, doc.CredentialGroup)
	}
	return count, nil
}

// catalogDefinitionCache keeps recently used definitions, least recently used
// out first, within a budget of source bytes. Callers treat a definition as
// read-only: the same pointer is handed to every caller while it is cached.
type catalogDefinitionCache struct {
	mu      sync.Mutex
	limit   int
	used    int
	order   *list.List // front = most recent; values are *catalogCachedDefinition
	bySlug  map[string]*list.Element
	parses  atomic.Int64 // full definition parses, for tests and diagnostics
	peakUse int
}

type catalogCachedDefinition struct {
	slug string
	size int
	app  *AppTemplate
}

func newCatalogDefinitionCache(limit int) *catalogDefinitionCache {
	return &catalogDefinitionCache{limit: limit, order: list.New(), bySlug: map[string]*list.Element{}}
}

// load returns the definition for entry, parsing its file when it is not
// cached. A missing or invalid file is logged and reported as nil, the same
// answer Get gives for an unknown slug.
func (cache *catalogDefinitionCache) load(source fs.FS, slug string, entry *catalogIndexEntry) *AppTemplate {
	cache.mu.Lock()
	if hit, ok := cache.bySlug[slug]; ok {
		cache.order.MoveToFront(hit)
		app := hit.Value.(*catalogCachedDefinition).app
		cache.mu.Unlock()
		return app
	}
	cache.mu.Unlock()

	// Parse outside the lock: two callers may parse the same file at once,
	// and the second result replaces nothing.
	data, err := fs.ReadFile(source, entry.File)
	if err != nil {
		log.Printf("[CATALOG] cannot read %s: %v", entry.File, err)
		return nil
	}
	app := &AppTemplate{}
	if err := json.Unmarshal(data, app); err != nil {
		log.Printf("[CATALOG] %s: invalid JSON: %v", entry.File, err)
		return nil
	}
	if app.Slug != slug {
		log.Printf("[CATALOG] %s: slug %q does not match the indexed %q", entry.File, app.Slug, slug)
		return nil
	}
	cache.parses.Add(1)

	cache.mu.Lock()
	defer cache.mu.Unlock()
	if hit, ok := cache.bySlug[slug]; ok {
		cache.order.MoveToFront(hit)
		return hit.Value.(*catalogCachedDefinition).app
	}
	cache.bySlug[slug] = cache.order.PushFront(&catalogCachedDefinition{slug: slug, size: len(data), app: app})
	cache.used += len(data)
	// Always keep the definition just loaded, even one larger than the
	// budget: its caller is about to use it.
	for cache.used > cache.limit && cache.order.Len() > 1 {
		oldest := cache.order.Back()
		dropped := cache.order.Remove(oldest).(*catalogCachedDefinition)
		delete(cache.bySlug, dropped.slug)
		cache.used -= dropped.size
	}
	if cache.used > cache.peakUse {
		cache.peakUse = cache.used
	}
	return app
}

func (cache *catalogDefinitionCache) drop(slug string) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if hit, ok := cache.bySlug[slug]; ok {
		dropped := cache.order.Remove(hit).(*catalogCachedDefinition)
		delete(cache.bySlug, slug)
		cache.used -= dropped.size
	}
}

// newDeferredCatalog returns a catalog that runs load on first use. The
// gateway helper process answers tools/list and most calls without ever
// reading the catalog, so it should not pay for one.
func newDeferredCatalog(load func() *AppCatalog) *AppCatalog {
	c := NewAppCatalog()
	c.deferred = load
	return c
}

// ensure runs a deferred load once. Loaders and replaceWith never call it.
func (c *AppCatalog) ensure() {
	if c.deferred == nil {
		return
	}
	c.deferredOnce.Do(func() {
		if next := c.deferred(); next != nil {
			c.replaceWith(next)
		}
	})
}

// sortSummaries is the order List returns.
func sortSummaries(summaries []AppSummary) {
	sort.Slice(summaries, func(i, j int) bool {
		return summaries[i].Name < summaries[j].Name
	})
}

// RuntimeApps returns the full definition of every entry with a runtime
// block, in List's order. The provider lists walk these on every call; going
// through List and Get instead would parse the whole catalog each time.
func (c *AppCatalog) RuntimeApps() []*AppTemplate {
	c.ensure()
	c.mu.RLock()
	defer c.mu.RUnlock()
	var out []*AppTemplate
	for _, app := range c.apps {
		if app.Runtime != nil {
			out = append(out, app)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
