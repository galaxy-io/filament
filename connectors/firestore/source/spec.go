package firestore

import "github.com/galaxy-io/filament"

// sourceName is the catalog name the source registers under.
const sourceName = "firestore"

// Spec describes the source's configuration, modes and write policies.
func (s *Source) Spec() filament.ConnectorSpec {
	return filament.ConnectorSpec{
		Name:         sourceName,
		DisplayName:  "Cloud Firestore",
		Description:  "Google's serverless document database for Firebase and Google Cloud, read as full snapshots or incrementally on a timestamp field.",
		DarkLogoURL:  "https://cdn.getgalaxy.io/sources/source-icon-firestore-dark.svg",
		LightLogoURL: "https://cdn.getgalaxy.io/sources/source-icon-firestore-light.svg",
		Version:      "1",
		IsPreview:    true,
		Modes:        []filament.ReadMode{filament.ModeFull, filament.ModeIncremental},
		SourcePolicies: filament.SourcePolicies(
			filament.IngestionFullReplace,
			filament.IngestionFullUpsert,
			filament.IngestionFullAppend,
			filament.IngestionIncrementalAppend,
			filament.IngestionIncrementalUpsert,
		),
		Config: filament.ConfigSchema{Fields: []filament.ConfigField{
			{
				Name: fieldProjectID, Type: filament.FieldString, Scope: filament.ScopeConnection,
				Help: "Google Cloud project ID. Defaults to the project in the service account key",
			},
			{
				Name: fieldDatabaseID, Type: filament.FieldString, Default: defaultDatabaseID, Scope: filament.ScopeConnection,
				Help: "Firestore database ID. Most projects use (default)",
			},
			{
				Name: fieldCredentials, Type: filament.FieldSecret, Secret: true, Scope: filament.ScopeConnection,
				Help: "Service account key JSON with the Cloud Datastore Viewer role. Leave empty to use Application Default Credentials",
			},
		}},
		Resources: filament.ResourceCapabilities{Discoverable: true, PerResourceCursor: true},
	}
}
