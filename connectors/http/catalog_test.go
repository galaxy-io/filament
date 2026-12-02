package httpapi

import (
	"encoding/json"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/registry"
	"github.com/galaxy-io/filament/webhooks"
	"github.com/galaxy-io/filament/webhooks/stream"
)

func catalogSource(t *testing.T, key string) *Source {
	t.Helper()
	source, err := registry.DefaultSources.Resolve(key)
	if err != nil {
		t.Fatal(err)
	}
	return source.(*Source)
}

func catalogManifest(t *testing.T, name, version string) []byte {
	t.Helper()
	data, err := catalogFS.ReadFile("manifests/" + name + "/" + version + "/manifest.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestEmbeddedCatalogRegistration(t *testing.T) {
	entries, err := loadCatalog(catalogFS)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		t.Run(entry.key(), func(t *testing.T) {
			spec, err := registry.DefaultSources.Spec(entry.key())
			if err != nil {
				t.Fatal(err)
			}
			if spec.Name != entry.key() || spec.Version != entry.version || spec.IsPreview != entry.isPreview {
				t.Fatalf("incorrect catalog identity: %#v", spec)
			}
			if entry.provider != nil {
				// A webhook-only provider is served by the webhook source.
				if alias, err := registry.DefaultSources.Spec(entry.name); entry.isDefault && (err != nil || alias.Version != entry.version) {
					t.Fatalf("default did not resolve to concrete version: %#v, %v", alias, err)
				}
				return
			}
			source := catalogSource(t, entry.key())
			second := catalogSource(t, entry.key())
			if source == second || source.embeddedManifest == second.embeddedManifest {
				t.Fatal("source instances share mutable state")
			}
			if entry.isDefault && catalogSource(t, entry.name).Spec().Name != entry.key() {
				t.Fatal("default did not resolve to concrete version")
			}
		})
	}
	specs := registry.DefaultSources.Specs()
	for _, entry := range entries {
		count, aliases := 0, 0
		for _, spec := range specs {
			if spec.Name == entry.name {
				aliases++
				if entry.isDefault && (spec.Version != entry.version || spec.IsPreview != entry.isPreview) {
					t.Fatalf("alias metadata = %#v", spec)
				}
			}
			if spec.Name == entry.key() {
				count++
			}
		}
		if entry.isDefault && aliases != 1 {
			t.Fatalf("alias %s listed %d times", entry.name, aliases)
		}
		if count != 1 {
			t.Fatalf("%s listed %d times", entry.key(), count)
		}
	}
}

func testCatalog(t *testing.T) fstest.MapFS {
	t.Helper()
	registration := catalogRegistry{SchemaVersion: 1, Name: "example", DefaultVersion: "v2", Versions: map[string]catalogVersion{
		"v1": {IsPreview: true}, "v2": {IsPreview: true},
	}}
	data, err := json.Marshal(registration)
	if err != nil {
		t.Fatal(err)
	}
	return fstest.MapFS{
		"manifests/example/registry.json":    {Data: data},
		"manifests/example/v1/manifest.yaml": {Data: exampleAPImanifest(t, "v1")},
		"manifests/example/v2/manifest.yaml": {Data: exampleAPImanifest(t, "v2")},
	}
}

func TestCatalogMultipleVersions(t *testing.T) {
	entries, err := loadCatalog(testCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].key() != "example@v1" || entries[1].key() != "example@v2" || entries[0].isDefault || !entries[1].isDefault {
		t.Fatalf("entries: %#v", entries)
	}
	sources := registry.NewSources()
	for _, entry := range entries {
		sources.RegisterWithPreview(entry.key(), entry.isPreview, entry.source)
	}
	sources.RegisterAlias("example", "example@v2")
	for _, key := range []string{"example@v1", "example@v2", "example"} {
		spec, err := sources.Spec(key)
		if err != nil {
			t.Fatal(err)
		}
		wantVersion := "v2"
		if key == "example@v1" {
			wantVersion = "v1"
		}
		if spec.Version != wantVersion || spec.APIVersion != wantVersion || spec.Name != "example@"+wantVersion {
			t.Fatalf("%s: %#v", key, spec)
		}
	}
	if _, err := sources.Resolve("example@v3"); err == nil {
		t.Fatal("unknown version resolved")
	}
}

func TestCatalogRejectsInvalidEntries(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(fstest.MapFS)
		want   string
	}{
		{"missing registry", func(f fstest.MapFS) { delete(f, "manifests/example/registry.json") }, "registry.json"},
		{"missing manifest", func(f fstest.MapFS) { delete(f, "manifests/example/v2/manifest.yaml") }, "v2/manifest.yaml"},
		{"invalid manifest", func(f fstest.MapFS) { f["manifests/example/v2/manifest.yaml"].Data = []byte("version: 99") }, "v2/manifest.yaml"},
		{"mismatched manifest name", func(f fstest.MapFS) {
			f["manifests/example/v2/manifest.yaml"].Data = []byte(strings.Replace(string(f["manifests/example/v2/manifest.yaml"].Data), "name: example", "name: other", 1))
		}, "name must match registry"},
		{"unlisted version", func(f fstest.MapFS) {
			f["manifests/example/v3/manifest.yaml"] = f["manifests/example/v1/manifest.yaml"]
		}, "unlisted version"},
		{"flat manifest", func(f fstest.MapFS) { f["manifests/old.yaml"] = &fstest.MapFile{Data: []byte("version: 1")} }, "expected connector directory"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			files := testCatalog(t)
			test.mutate(files)
			entries, err := loadCatalog(files)
			if err == nil || !strings.Contains(err.Error(), test.want) || entries != nil {
				t.Fatalf("entries=%v err=%v, want %q", entries, err, test.want)
			}
		})
	}
	for _, test := range []struct{ name, document, want string }{
		{"unknown field", `{"schema_version":1,"extra":true}`, "unknown field"},
		{"unsupported schema", `{"schema_version":2}`, "unsupported schema_version"},
		{"name mismatch", `{"schema_version":1,"name":"other"}`, "name must match directory"},
		{"missing default", `{"schema_version":1,"name":"example","versions":{"v1":{"is_preview":true}}}`, "default_version"},
		{"missing preview", `{"schema_version":1,"name":"example","default_version":"v1","versions":{"v1":{}}}`, "is_preview is required"},
		{"invalid version", `{"schema_version":1,"name":"example","default_version":"../v1","versions":{"../v1":{"is_preview":true}}}`, "invalid API version"},
		{"invalid preview", `{"schema_version":1,"name":"example","default_version":"v1","versions":{"v1":{"is_preview":"experimental"}}}`, "is_preview must be a boolean"},
		{"null preview", `{"schema_version":1,"name":"example","default_version":"v1","versions":{"v1":{"is_preview":null}}}`, "is_preview must be a boolean"},
		{"trailing JSON", `{} {}`, "one JSON document"},
	} {
		t.Run(test.name, func(t *testing.T) {
			files := testCatalog(t)
			files["manifests/example/registry.json"].Data = []byte(test.document)
			if _, err := loadCatalog(files); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error=%v, want %q", err, test.want)
			}
		})
	}
	t.Run("empty catalog", func(t *testing.T) {
		if _, err := loadCatalog(fstest.MapFS{"manifests": {Mode: fs.ModeDir}}); err == nil {
			t.Fatal("empty catalog accepted")
		}
	})
}

// Use a synthetic provider for version-selection fixtures, not invented vendor releases.
func exampleAPImanifest(t *testing.T, version string) []byte {
	t.Helper()
	declaration := ""
	if version != unversionedAPI {
		declaration = `api_version: "` + version + `"`
	}
	return []byte(`version: 1
name: example
display_name: Example
description: Example API
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
` + declaration + `
connection:
  base_url: https://example.com
resources:
  - name: items
    path: /items
    primary_key: [id]
    fields:
      id: string
`)
}

func TestCatalogAPIVersionIdentifiers(t *testing.T) {
	for _, version := range []string{"v2", "v8", "3.0", "2022-11-28", "2026-07", "2026-07-29.dahlia", "unversioned"} {
		t.Run(version, func(t *testing.T) {
			registration := catalogRegistry{SchemaVersion: 1, Name: "example", DefaultVersion: version, Versions: map[string]catalogVersion{version: {IsPreview: true}}}
			data, err := json.Marshal(registration)
			if err != nil {
				t.Fatal(err)
			}
			files := fstest.MapFS{
				"manifests/example/registry.json":                 {Data: data},
				"manifests/example/" + version + "/manifest.yaml": {Data: exampleAPImanifest(t, version)},
			}
			entries, err := loadCatalog(files)
			if err != nil {
				t.Fatal(err)
			}
			spec := entries[0].source().Spec()
			wantAPI := version
			if version == unversionedAPI {
				wantAPI = ""
			}
			if spec.Name != "example@"+version || spec.Version != version || spec.APIVersion != wantAPI {
				t.Fatalf("spec=%+v", spec)
			}

			// A directory cannot claim a different version than its API contract.
			files["manifests/example/"+version+"/manifest.yaml"].Data = exampleAPImanifest(t, "v999")
			if _, err := loadCatalog(files); err == nil || !strings.Contains(err.Error(), "api_version") {
				t.Fatalf("mismatched API version: %v", err)
			}
			if version != unversionedAPI {
				files["manifests/example/"+version+"/manifest.yaml"].Data = exampleAPImanifest(t, unversionedAPI)
				if _, err := loadCatalog(files); err == nil || !strings.Contains(err.Error(), "api_version") {
					t.Fatalf("missing API version: %v", err)
				}
			}
		})
	}
}

func TestCatalogRejectsUnsafeAPIVersionPaths(t *testing.T) {
	for _, version := range []string{"", ".", "..", "../v2", "v2/nested", "v2\\nested", "/v2", "v2@other", "v2?x", "v2 ", ".hidden"} {
		t.Run(version, func(t *testing.T) {
			registration := catalogRegistry{SchemaVersion: 1, Name: "example", DefaultVersion: version, Versions: map[string]catalogVersion{version: {IsPreview: true}}}
			data, err := json.Marshal(registration)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := loadCatalog(fstest.MapFS{"manifests/example/registry.json": {Data: data}}); err == nil || !strings.Contains(err.Error(), "invalid API version") {
				t.Fatalf("version %q: %v", version, err)
			}
		})
	}
}

func TestCatalogExpandsManifestFragments(t *testing.T) {
	files := testCatalog(t)
	root := files["manifests/example/v2/manifest.yaml"]
	declaration, resources, ok := strings.Cut(string(root.Data), "resources:\n")
	if !ok {
		t.Fatal("fixture has no resources")
	}
	root.Data = []byte(declaration + "includes: [resources/items.yaml]\n")
	files["manifests/example/v2/resources/items.yaml"] = &fstest.MapFile{Data: []byte("resources:\n" + resources)}
	entries, err := loadCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	// Registered entries retain expanded bytes rather than depending on files at runtime.
	delete(files, "manifests/example/v2/resources/items.yaml")
	for _, entry := range entries {
		if entry.version != "v2" {
			continue
		}
		first, second := entry.source().(*Source), entry.source().(*Source)
		if first.manifestErr != nil || second.manifestErr != nil {
			t.Fatalf("expanded source failed: %v %v", first.manifestErr, second.manifestErr)
		}
		if len(first.embeddedManifest.Resources) != 1 || first.embeddedManifest.Resources[0].Name != "items" {
			t.Fatal("fragment resource missing")
		}
		first.embeddedManifest.Resources[0].Path = "/changed"
		if second.embeddedManifest.Resources[0].Path != "/items" {
			t.Fatal("source instances share fragment state")
		}
		return
	}
	t.Fatal("composed version missing")
}

// A webhook-only manifest is served by the generic webhook source, configured
// from the manifest. It has no API, so it adds no ingestion setting and reads
// every delivery as a message for a resource the connection names.
func TestCatalogServesWebhookProvider(t *testing.T) {
	registration, err := json.Marshal(catalogRegistry{SchemaVersion: 1, Name: "forms", DefaultVersion: unversionedAPI, Versions: map[string]catalogVersion{
		unversionedAPI: {IsPreview: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := loadCatalog(fstest.MapFS{
		"manifests/forms/registry.json": {Data: registration},
		"manifests/forms/unversioned/manifest.yaml": {Data: []byte(`version: 1
name: forms
display_name: Forms
description: Webhook-only fixture.
dark_logo_url: https://example.com/dark.svg
light_logo_url: https://example.com/light.svg
webhook:
  dynamic_resources: true
  verifier:
    profile: hmac
    params:
      signature: {header: X-Signature}
      delivery_id: {header: X-Delivery}
      key: {min_length: 32}
  setup: Post to {{delivery_url}} followed by the resource name.
`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	sources := registry.NewSources()
	registerCatalog(sources, entries)
	for _, key := range []string{"forms", "forms@unversioned"} {
		source, err := sources.Resolve(key)
		if err != nil {
			t.Fatal(err)
		}
		spec := source.Spec()
		if spec.Name != "forms@unversioned" || spec.DisplayName != "Forms" || spec.Version != unversionedAPI || spec.APIVersion != "" {
			t.Fatalf("%s: identity %#v", key, spec)
		}
		hook := spec.Webhook
		if hook == nil || hook.Verifier != webhooks.HMAC || !hook.DynamicResources || hook.IngestionField != "" ||
			len(hook.Resources) != 0 || hook.Setup == "" || !strings.Contains(string(hook.VerifierParams), `"min_length":32`) {
			t.Fatalf("%s: webhook spec %#v", key, hook)
		}
		if !hook.Enabled(filament.NewConfig(nil)) {
			t.Fatalf("%s: a connection with no settings does not receive webhooks", key)
		}
		if _, err := webhooks.BuildVerifier(hook.Verifier, hook.VerifierParams); err != nil {
			t.Fatalf("%s: verifier does not build: %v", key, err)
		}
		if spec.Stream == nil || spec.Stream.Input != filament.InputMessages {
			t.Fatalf("%s: stream %#v", key, spec.Stream)
		}
		if _, ok := source.(stream.InboxReader); !ok {
			t.Fatalf("%s: source cannot attach to the webhook inbox", key)
		}
		if _, ok := source.(filament.MessageSchemaSource); !ok {
			t.Fatalf("%s: source cannot project message columns", key)
		}
	}
	first, _ := sources.Resolve("forms")
	second, _ := sources.Resolve("forms")
	if first == second {
		t.Fatal("source instances are shared")
	}
}
