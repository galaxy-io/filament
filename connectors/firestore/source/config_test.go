package firestore

import (
	"strings"
	"testing"

	"github.com/galaxy-io/filament"
)

const testKey = `{"type":"service_account","project_id":"key-project","client_email":"reader@key-project.iam.gserviceaccount.com","private_key":"-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----\n"}`

func TestParseSettings(t *testing.T) {
	tests := []struct {
		name    string
		cfg     map[string]any
		want    settings
		wantErr string
	}{
		{
			name: "project with application default credentials",
			cfg:  map[string]any{fieldProjectID: " my-project "},
			want: settings{projectID: "my-project", databaseID: defaultDatabaseID},
		},
		{
			name: "named database",
			cfg:  map[string]any{fieldProjectID: "my-project", fieldDatabaseID: "analytics"},
			want: settings{projectID: "my-project", databaseID: "analytics"},
		},
		{
			name: "project from key",
			cfg:  map[string]any{fieldCredentials: testKey},
			want: settings{projectID: "key-project", databaseID: defaultDatabaseID, credentials: []byte(testKey)},
		},
		{
			name: "explicit project overrides key",
			cfg:  map[string]any{fieldProjectID: "other", fieldCredentials: testKey},
			want: settings{projectID: "other", databaseID: defaultDatabaseID, credentials: []byte(testKey)},
		},
		{
			name:    "no project",
			cfg:     map[string]any{},
			wantErr: "project_id is required",
		},
		{
			name:    "malformed key",
			cfg:     map[string]any{fieldProjectID: "p", fieldCredentials: `{"private_key": "secret`},
			wantErr: "not valid JSON",
		},
		{
			name:    "not a service account",
			cfg:     map[string]any{fieldProjectID: "p", fieldCredentials: `{"type":"authorized_user"}`},
			wantErr: `got type "authorized_user"`,
		},
		{
			name:    "incomplete key",
			cfg:     map[string]any{fieldProjectID: "p", fieldCredentials: `{"type":"service_account"}`},
			wantErr: "missing client_email or private_key",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseSettings(filament.NewConfig(tt.cfg))
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got.projectID != tt.want.projectID || got.databaseID != tt.want.databaseID || string(got.credentials) != string(tt.want.credentials) {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestParseSettingsDoesNotLeakKey(t *testing.T) {
	_, err := parseSettings(filament.NewConfig(map[string]any{
		fieldProjectID:   "p",
		fieldCredentials: `{"private_key": "TOP-SECRET`,
	}))
	if err == nil || strings.Contains(err.Error(), "TOP-SECRET") {
		t.Fatalf("err = %v, want an error that does not quote the key", err)
	}
}

func TestSpecFieldsMatchConfig(t *testing.T) {
	spec := New().Spec()
	if spec.Name != sourceName || !spec.IsPreview {
		t.Fatalf("spec name %q preview %v", spec.Name, spec.IsPreview)
	}
	fields := map[string]filament.ConfigField{}
	for _, f := range spec.Config.Fields {
		fields[f.Name] = f
	}
	for _, name := range []string{fieldProjectID, fieldDatabaseID, fieldCredentials} {
		if _, ok := fields[name]; !ok {
			t.Errorf("spec is missing field %q", name)
		}
	}
	if f := fields[fieldCredentials]; f.Type != filament.FieldSecret || !f.Secret {
		t.Errorf("credentials_json must be a secret field")
	}
}
