package export

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/galaxy-io/filament/connectors/http/manifest"
)

// zipArchive builds a ZIP carrying the given (name, content) pairs in order.
func zipArchive(t *testing.T, files ...[2]string) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for _, file := range files {
		w, err := zw.Create(file[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(file[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func gzipNDJSON(t *testing.T, rows ...string) string {
	t.Helper()
	return string(gzipExport(t, strings.Join(rows, "\n")+"\n"))
}

// The export API nests gzip members one directory deep and may emit several
// independent gzip streams for the same hour. Every member must decompress
// and decode on its own.
func TestDecodeZIPGzipMembers(t *testing.T) {
	archive := zipArchive(t,
		[2]string{"123/", ""},
		[2]string{"123/123_2026-01-10_00#1.json.gz", gzipNDJSON(t,
			`{"id":"a1","updated_at":"2026-01-10T01:00:00Z"}`,
			`{"id":"a2","updated_at":"2026-01-10T05:30:00Z"}`,
		)},
		[2]string{"123/123_2026-01-10_01#1.json.gz", gzipNDJSON(t,
			`{"id":"b1","updated_at":"2026-01-09T12:00:00Z"}`,
		)},
	)
	spec := manifest.ExportResult{Archive: "zip", Files: "*/*.gz", Compression: "gzip", Format: "ndjson"}
	var ids []string
	err := decodeExport(t.Context(), bytes.NewReader(archive), spec, func(row map[string]any) error {
		ids = append(ids, fmt.Sprint(row["id"]))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(ids, ",") != "a1,a2,b1" {
		t.Fatalf("ids = %v, want a1,a2,b1", ids)
	}
}

// An empty member is a legitimate hour with no events. It must not fail the
// archive or block its siblings.
func TestDecodeZIPGzipEmptyMember(t *testing.T) {
	spec := manifest.ExportResult{Archive: "zip", Files: "*/*.gz", Compression: "gzip", Format: "ndjson"}
	t.Run("alongside data", func(t *testing.T) {
		archive := zipArchive(t,
			[2]string{"123/123_2026-01-10_00#1.json.gz", gzipNDJSON(t)},
			[2]string{"123/123_2026-01-10_01#1.json.gz", gzipNDJSON(t, `{"id":"a1","updated_at":"2026-01-10T01:00:00Z"}`)},
		)
		count := 0
		if err := decodeExport(t.Context(), bytes.NewReader(archive), spec, func(map[string]any) error { count++; return nil }); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("rows = %d, want 1", count)
		}
	})
	t.Run("only empty members", func(t *testing.T) {
		archive := zipArchive(t,
			[2]string{"123/123_2026-01-10_00#1.json.gz", gzipNDJSON(t)},
			[2]string{"123/123_2026-01-10_01#1.json.gz", gzipNDJSON(t)},
		)
		count := 0
		if err := decodeExport(t.Context(), bytes.NewReader(archive), spec, func(map[string]any) error { count++; return nil }); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("rows = %d, want 0", count)
		}
	})
}

// A ZIP whose members do not match the files pattern has nothing to decode.
func TestDecodeZIPNoMatchingFiles(t *testing.T) {
	archive := zipArchive(t,
		[2]string{"123/", ""},
		[2]string{"readme.txt", "not an export"},
	)
	spec := manifest.ExportResult{Archive: "zip", Files: "*/*.gz", Compression: "gzip", Format: "ndjson"}
	err := decodeExport(t.Context(), bytes.NewReader(archive), spec, func(map[string]any) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "no matching files") {
		t.Fatalf("err = %v, want no matching files", err)
	}
}

// The first member decodes, then the second fails. Whether the corruption is
// detected before or after the member's rows decode, the run must surface the
// error rather than accept a partial archive.
func TestDecodeZIPCorruptSecondMember(t *testing.T) {
	spec := manifest.ExportResult{Archive: "zip", Files: "*/*.gz", Compression: "gzip", Format: "ndjson"}
	corrupt := func(mutate func([]byte)) []byte {
		t.Helper()
		raw := zipArchive(t,
			[2]string{"123/a.json.gz", gzipNDJSON(t, `{"id":"a1","updated_at":"2026-01-10T01:00:00Z"}`)},
			[2]string{"123/b.json.gz", gzipNDJSON(t, `{"id":"b1","updated_at":"2026-01-10T02:00:00Z"}`)},
		)
		return rewriteMember(t, raw, "123/b.json.gz", mutate)
	}
	t.Run("header", func(t *testing.T) {
		// Break the gzip magic so the member never opens: nothing from it decodes.
		raw := corrupt(func(body []byte) { body[2] ^= 0xFF })
		var ids []string
		err := decodeExport(t.Context(), bytes.NewReader(raw), spec, func(row map[string]any) error {
			ids = append(ids, fmt.Sprint(row["id"]))
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "open gzip member") {
			t.Fatalf("err = %v, want open gzip member error", err)
		}
		if strings.Join(ids, ",") != "a1" {
			t.Fatalf("ids = %v, want only the intact member", ids)
		}
	})
	t.Run("trailer", func(t *testing.T) {
		// Break the checksum trailer: the payload decodes, the drain validates it.
		raw := corrupt(func(body []byte) { body[len(body)-1] ^= 0xFF })
		var ids []string
		err := decodeExport(t.Context(), bytes.NewReader(raw), spec, func(row map[string]any) error {
			ids = append(ids, fmt.Sprint(row["id"]))
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "ZIP member") {
			t.Fatalf("err = %v, want ZIP member error", err)
		}
		if len(ids) == 0 || ids[0] != "a1" {
			t.Fatalf("ids = %v, want the intact member first", ids)
		}
	})
}

// rewriteMember rewrites one ZIP member's bytes through mutate.
func rewriteMember(t *testing.T, archive []byte, member string, mutate func([]byte)) []byte {
	t.Helper()
	out := &bytes.Buffer{}
	zw := zip.NewWriter(out)
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if f.Name == member {
			mutate(body)
		}
		w, err := zw.Create(f.Name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// A ZIP cut short of its central directory cannot be trusted.
func TestDecodeZIPTruncatedArchive(t *testing.T) {
	archive := zipArchive(t,
		[2]string{"123/a.json.gz", gzipNDJSON(t, `{"id":"a1","updated_at":"2026-01-10T01:00:00Z"}`)},
	)
	archive = archive[:len(archive)*2/3]
	spec := manifest.ExportResult{Archive: "zip", Files: "*/*.gz", Compression: "gzip", Format: "ndjson"}
	err := decodeExport(t.Context(), bytes.NewReader(archive), spec, func(map[string]any) error { return nil })
	if err == nil {
		t.Fatal("accepted a truncated archive")
	}
}

// A corrupt line inside an intact member fails the run and never reaches the
// checkpoint.
func TestDecodeZIPInvalidNDJSON(t *testing.T) {
	archive := zipArchive(t,
		[2]string{"123/a.json.gz", gzipNDJSON(t, `{"id":"a1","updated_at":"2026-01-10T01:00:00Z"}`, "not json")},
	)
	spec := manifest.ExportResult{Archive: "zip", Files: "*/*.gz", Compression: "gzip", Format: "ndjson"}
	err := decodeExport(t.Context(), bytes.NewReader(archive), spec, func(map[string]any) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "invalid NDJSON") {
		t.Fatalf("err = %v, want invalid NDJSON", err)
	}
}

// The uncompressed budget is shared across members, so a ZIP cannot expand
// past the limit one small member at a time. Each member fits the cap on its
// own (12 and 24 bytes under 30), so only the shared total can fail the read.
func TestDecodeZIPUncompressedBudgetShared(t *testing.T) {
	archive := zipArchive(t,
		[2]string{"123/a.json.gz", gzipNDJSON(t, `{"id":"a1"}`)},
		[2]string{"123/b.json.gz", gzipNDJSON(t, `{"id":"b1"}`, `{"id":"b2"}`)},
	)
	spec := manifest.ExportResult{Archive: "zip", Files: "*/*.gz", Compression: "gzip", Format: "ndjson", MaxUncompressedBytes: 30}
	err := decodeExport(t.Context(), bytes.NewReader(archive), spec, func(map[string]any) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "byte limit") {
		t.Fatalf("err = %v, want byte limit error", err)
	}
}
