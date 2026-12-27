//go:build integration

package bigquery

import (
	"os"
	"testing"

	"cloud.google.com/go/bigquery"

	"github.com/galaxy-io/filament/conform/conformtest"
)

func TestLiveCatalogConformance(t *testing.T) {
	const env = "FILAMENT_TEST_BIGQUERY_TABLE"
	table := os.Getenv(env)
	if table == "" {
		t.Skip("set " + env + " to a decimal fixture table")
	}
	ctx := t.Context()
	project := os.Getenv("FILAMENT_TEST_BIGQUERY_PROJECT")
	client, err := bigquery.NewClient(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()
	s := &Sink{client: client, project: project, dataset: os.Getenv("FILAMENT_TEST_BIGQUERY_DATASET")}
	live, err := s.DestinationColumns(ctx, table)
	if err != nil {
		t.Fatal(err)
	}
	conformtest.LiveDecimal(t, live, s.Spec().Types)
}
