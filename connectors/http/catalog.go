package httpapi

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/galaxy-io/filament"
	"github.com/galaxy-io/filament/connectors/http/manifest"
	"github.com/galaxy-io/filament/connectors/webhook"
)

//go:embed manifests
var catalogFS embed.FS

// Registry version keys identify upstream API versions, matching YAML api_version.
type catalogRegistry struct {
	SchemaVersion  int                       `json:"schema_version"`
	Name           string                    `json:"name"`
	DefaultVersion string                    `json:"default_version"`
	Versions       map[string]catalogVersion `json:"versions"`
}

type catalogVersion struct {
	IsPreview bool `json:"is_preview"`
}

func (v *catalogVersion) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	value, ok := fields["is_preview"]
	if !ok {
		return fmt.Errorf("is_preview is required")
	}
	if len(fields) != 1 {
		return fmt.Errorf("unknown catalog version field")
	}
	if string(value) != "true" && string(value) != "false" {
		return fmt.Errorf("is_preview must be a boolean")
	}
	return json.Unmarshal(value, &v.IsPreview)
}

type catalogEntry struct {
	name      string
	version   string
	isPreview bool
	isDefault bool
	data      []byte
	// provider is set for a webhook-only manifest, which the generic webhook
	// source serves instead of the HTTP engine.
	provider *webhook.Provider
}

var catalogName = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// API versions may be majors, dates, or vendor release identifiers. Require a
// single safe path component without imposing Filament's own version numbering.
var catalogAPIVersion = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

const unversionedAPI = "unversioned"

// loadCatalog validates every entry before its caller mutates the registry.
// Reading through fs.FS keeps startup discovery and tests on the same path.
func loadCatalog(files fs.FS) ([]catalogEntry, error) {
	return loadCatalogRoot(files, "manifests")
}

func loadCatalogRoot(files fs.FS, directory string) ([]catalogEntry, error) {
	dirs, err := fs.ReadDir(files, directory)
	if err != nil {
		return nil, err
	}
	var entries []catalogEntry
	for _, dir := range dirs {
		// Kubernetes projected volumes keep atomic-update data in hidden entries
		// and expose connector directories through symlinks.
		if strings.HasPrefix(dir.Name(), ".") {
			continue
		}
		root := path.Join(directory, dir.Name())
		info, err := fs.Stat(files, root)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() || !catalogName.MatchString(dir.Name()) {
			return nil, fmt.Errorf("%s: expected connector directory", root)
		}
		registryPath := path.Join(root, "registry.json")
		data, err := fs.ReadFile(files, registryPath)
		if err != nil {
			return nil, err
		}
		var registration catalogRegistry
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&registration); err != nil {
			return nil, fmt.Errorf("%s: %w", registryPath, err)
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			return nil, fmt.Errorf("%s: expected one JSON document", registryPath)
		}
		if registration.SchemaVersion != 1 {
			return nil, fmt.Errorf("%s: unsupported schema_version %d", registryPath, registration.SchemaVersion)
		}
		if registration.Name != dir.Name() {
			return nil, fmt.Errorf("%s: name must match directory %q", registryPath, dir.Name())
		}
		if _, ok := registration.Versions[registration.DefaultVersion]; !ok {
			return nil, fmt.Errorf("%s: default_version %q is not listed", registryPath, registration.DefaultVersion)
		}
		versions := make([]string, 0, len(registration.Versions))
		for version := range registration.Versions {
			versions = append(versions, version)
		}
		sort.Strings(versions)
		for _, version := range versions {
			entry, err := loadCatalogEntry(files, root, registration, version)
			if err != nil {
				return nil, err
			}
			entries = append(entries, entry)
		}
		// Catch forgotten registry entries rather than silently omitting new versions.
		children, err := fs.ReadDir(files, root)
		if err != nil {
			return nil, err
		}
		for _, child := range children {
			if strings.HasPrefix(child.Name(), ".") {
				continue
			}
			info, err := fs.Stat(files, path.Join(root, child.Name()))
			if err != nil {
				return nil, err
			}
			if info.IsDir() {
				if _, ok := registration.Versions[child.Name()]; !ok {
					return nil, fmt.Errorf("%s: unlisted version directory %q", registryPath, child.Name())
				}
			}
		}
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("manifests: catalog is empty")
	}
	return entries, nil
}

// loadCatalogEntry validates and loads one upstream API version.
func loadCatalogEntry(files fs.FS, root string, registration catalogRegistry, version string) (catalogEntry, error) {
	registryPath := path.Join(root, "registry.json")
	if !catalogAPIVersion.MatchString(version) {
		return catalogEntry{}, fmt.Errorf("%s: invalid API version %q (must be a safe directory name)", registryPath, version)
	}
	release := registration.Versions[version]
	manifestPath := path.Join(root, version, "manifest.yaml")
	data, err := manifest.ReadFS(files, manifestPath)
	if err != nil {
		return catalogEntry{}, fmt.Errorf("%s: %w", manifestPath, err)
	}
	parsed, err := manifest.Parse(data)
	if err != nil {
		return catalogEntry{}, fmt.Errorf("%s: %w", manifestPath, err)
	}
	if parsed.Name != registration.Name {
		return catalogEntry{}, fmt.Errorf("%s: name must match registry name %q", manifestPath, registration.Name)
	}
	if version == unversionedAPI {
		if parsed.APIVersion != "" {
			return catalogEntry{}, fmt.Errorf("%s: unversioned directory requires api_version to be omitted", manifestPath)
		}
	} else if parsed.APIVersion != version {
		return catalogEntry{}, fmt.Errorf("%s: api_version %q must match registry API version %q (use unversioned when api_version is omitted)", manifestPath, parsed.APIVersion, version)
	}
	if parsed.DisplayName == "" || parsed.Description == "" || parsed.DarkLogoURL == "" || parsed.LightLogoURL == "" {
		return catalogEntry{}, fmt.Errorf("%s: missing catalog presentation metadata", manifestPath)
	}
	entry := catalogEntry{name: registration.Name, version: version, isPreview: release.IsPreview, isDefault: version == registration.DefaultVersion, data: data}
	if parsed.IsWebhookProvider() {
		// Validation built the verifier from these params, so they encode.
		params, _ := parsed.Webhook.Verifier.ParamsJSON()
		entry.provider = &webhook.Provider{
			Name: entry.key(), DisplayName: parsed.DisplayName, Description: parsed.Description,
			DarkLogoURL: parsed.DarkLogoURL, LightLogoURL: parsed.LightLogoURL,
			Version: version, APIVersion: parsed.APIVersion,
			Verifier: parsed.Webhook.Verifier.Profile, VerifierParams: params,
			Setup: parsed.Webhook.Setup, SecretIssuer: parsed.Webhook.Secret,
		}
	}
	return entry, nil
}

func (entry catalogEntry) key() string { return entry.name + "@" + entry.version }

func (entry catalogEntry) source() filament.Source {
	if entry.provider != nil {
		provider := *entry.provider
		provider.VerifierParams = bytes.Clone(provider.VerifierParams)
		return webhook.NewProvider(provider)
	}
	// Parse per instance so mutable manifest maps and slices never cross runs.
	source := NewManifest(entry.data)
	source.name = entry.key()
	source.registeredAPIVersion = entry.version
	return source
}
