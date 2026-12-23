package zerobus

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/galaxy-io/filament/conform"
	"github.com/galaxy-io/filament/connectors/databricks/internal/connection"
	"github.com/galaxy-io/filament/connectors/internal/dbprofile"
)

// DestinationColumns reads the Delta schema through the same workspace
// identity as the ingest stream. No SQL warehouse is required.
func (s *Sink) DestinationColumns(ctx context.Context, resource string) (conform.Destination, error) {
	d := conform.Destination{FoldNames: true}
	d.Resource = resource
	endpoint := strings.TrimRight(s.resolved.WorkspaceURL, "/") + "/api/2.1/unity-catalog/tables/" + url.PathEscape(s.qualify(resource))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, http.NoBody)
	if err != nil {
		return d, err
	}
	client := connection.HTTPClient(s.resolved, 60*time.Second)
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return d, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound && s.create {
		return d, nil
	}
	if resp.StatusCode != http.StatusOK {
		return d, fmt.Errorf("databricks catalog table lookup returned HTTP %d", resp.StatusCode)
	}
	err = decodeTable(resp, &d)
	return d, err
}

func decodeTable(resp *http.Response, d *conform.Destination) error {
	var table struct {
		Columns []struct {
			Name      string
			Type      string `json:"type_name"`
			Precision int    `json:"type_precision"`
			Scale     int    `json:"type_scale"`
			Nullable  *bool
		}
		Constraints []struct {
			Key *struct {
				Names []string `json:"child_columns"`
			} `json:"primary_key_constraint"`
		} `json:"table_constraints"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&table); err != nil {
		return err
	}
	for _, k := range table.Constraints {
		if k.Key != nil {
			d.PrimaryKey = append(d.PrimaryKey, k.Key.Names...)
		}
	}
	for _, f := range table.Columns {
		c := dbprofile.Column{Name: f.Name, Type: f.Type, Precision: f.Precision, Scale: f.Scale, Nullable: f.Nullable == nil || *f.Nullable}
		if c.Type == "BYTE" {
			c.Type = "int8"
		}
		if c.Type == "FLOAT" {
			c.Type = "float32"
		}
		if c.Type == "TIMESTAMP_NTZ" {
			c.Scale = 6
		}
		c.Add(d)
	}
	return nil
}
