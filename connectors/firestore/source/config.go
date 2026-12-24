package firestore

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/galaxy-io/filament"
)

// Config field names.
const (
	fieldProjectID   = "project_id"
	fieldDatabaseID  = "database_id"
	fieldCredentials = "credentials_json"
)

// defaultDatabaseID is the database every Firestore project starts with.
const defaultDatabaseID = "(default)"

// settings is the parsed, validated connection configuration.
type settings struct {
	projectID  string
	databaseID string
	// credentials is the service account key JSON. Empty means Application
	// Default Credentials.
	credentials []byte
}

// serviceAccountKey holds the members of a key file the source checks.
type serviceAccountKey struct {
	Type        string `json:"type"`
	ProjectID   string `json:"project_id"`
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
}

// parseSettings validates cfg without touching the network. The project ID
// falls back to the one in the service account key.
func parseSettings(cfg filament.Config) (settings, error) {
	s := settings{
		projectID:  strings.TrimSpace(cfg.String(fieldProjectID)),
		databaseID: strings.TrimSpace(cfg.String(fieldDatabaseID)),
	}
	if s.databaseID == "" {
		s.databaseID = defaultDatabaseID
	}

	if raw := strings.TrimSpace(cfg.Secret(fieldCredentials)); raw != "" {
		var key serviceAccountKey
		if err := json.Unmarshal([]byte(raw), &key); err != nil {
			// The decoder error can quote key material, so it is not wrapped.
			return settings{}, errors.New("firestore source: credentials_json is not valid JSON")
		}
		if key.Type != "service_account" {
			return settings{}, fmt.Errorf("firestore source: credentials_json must be a service account key, got type %q", key.Type)
		}
		if key.ClientEmail == "" || key.PrivateKey == "" {
			return settings{}, errors.New("firestore source: credentials_json is missing client_email or private_key")
		}
		if s.projectID == "" {
			s.projectID = key.ProjectID
		}
		s.credentials = []byte(raw)
	}

	if s.projectID == "" {
		return settings{}, errors.New("firestore source: project_id is required when credentials_json does not name a project")
	}
	return s, nil
}
