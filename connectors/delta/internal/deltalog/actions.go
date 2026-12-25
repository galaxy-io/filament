// Package deltalog reads and writes the transaction log of a Delta Lake table
// stored by path: the JSON commits under _delta_log that record the table's
// protocol, metadata, and data files. It covers what a writer of reader
// version 1 and writer version 2 tables needs, and reads no checkpoints.
package deltalog

import (
	"encoding/json"
	"strconv"
)

// Action is one line of a commit. Exactly one field is set.
type Action struct {
	CommitInfo *CommitInfo `json:"commitInfo,omitempty"`
	Protocol   *Protocol   `json:"protocol,omitempty"`
	MetaData   *Metadata   `json:"metaData,omitempty"`
	Add        *Add        `json:"add,omitempty"`
	Remove     *Remove     `json:"remove,omitempty"`
}

// Protocol is the reader and writer versions a table requires.
type Protocol struct {
	MinReaderVersion int      `json:"minReaderVersion"`
	MinWriterVersion int      `json:"minWriterVersion"`
	ReaderFeatures   []string `json:"readerFeatures,omitempty"`
	WriterFeatures   []string `json:"writerFeatures,omitempty"`
}

// Metadata is a table's identity, schema, partitioning, and properties.
type Metadata struct {
	ID               string            `json:"id"`
	Name             string            `json:"name,omitempty"`
	Description      string            `json:"description,omitempty"`
	Format           Format            `json:"format"`
	SchemaString     string            `json:"schemaString"`
	PartitionColumns []string          `json:"partitionColumns"`
	Configuration    map[string]string `json:"configuration"`
	CreatedTime      *int64            `json:"createdTime,omitempty"`
}

// Format names the data files' format. Delta tables use parquet.
type Format struct {
	Provider string            `json:"provider"`
	Options  map[string]string `json:"options"`
}

// Add makes a data file part of the table.
type Add struct {
	// Path is relative to the table root, or an absolute URI, and URL-encoded.
	Path             string             `json:"path"`
	PartitionValues  map[string]*string `json:"partitionValues"`
	Size             int64              `json:"size"`
	ModificationTime int64              `json:"modificationTime"`
	DataChange       bool               `json:"dataChange"`
	Stats            string             `json:"stats,omitempty"`
}

// Remove takes a data file out of the table.
type Remove struct {
	Path                 string             `json:"path"`
	DeletionTimestamp    int64              `json:"deletionTimestamp"`
	DataChange           bool               `json:"dataChange"`
	ExtendedFileMetadata bool               `json:"extendedFileMetadata"`
	PartitionValues      map[string]*string `json:"partitionValues"`
	Size                 int64              `json:"size"`
}

// CommitInfo is provenance that readers ignore. TxnID names the commit, so a
// writer that cannot tell whether its commit landed can find it in the log.
type CommitInfo struct {
	Timestamp           int64             `json:"timestamp"`
	Operation           string            `json:"operation"`
	OperationParameters map[string]string `json:"operationParameters"`
	IsBlindAppend       *bool             `json:"isBlindAppend,omitempty"`
	OperationMetrics    map[string]string `json:"operationMetrics,omitempty"`
	EngineInfo          string            `json:"engineInfo,omitempty"`
	TxnID               string            `json:"txnId"`
}

// RemoveFor is the action that takes a live file out of the table at time ms.
func RemoveFor(add Add, ms int64) Remove {
	values := add.PartitionValues
	if values == nil {
		values = map[string]*string{}
	}
	return Remove{
		Path:                 add.Path,
		DeletionTimestamp:    ms,
		DataChange:           true,
		ExtendedFileMetadata: true,
		PartitionValues:      values,
		Size:                 add.Size,
	}
}

// Stats is a data file's statistics as an add action carries them. Only the
// row count is recorded; readers treat absent column bounds as unknown.
func Stats(numRecords int64) string {
	return `{"numRecords":` + strconv.FormatInt(numRecords, 10) + `}`
}

// encode renders actions as a commit: one JSON object per line.
func encode(actions []Action) ([]byte, error) {
	var out []byte
	for _, a := range actions {
		line, err := json.Marshal(a)
		if err != nil {
			return nil, err
		}
		out = append(out, line...)
		out = append(out, '\n')
	}
	return out, nil
}
