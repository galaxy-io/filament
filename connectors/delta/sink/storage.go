package delta

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awscfg "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"
	"gocloud.dev/blob"
	"gocloud.dev/blob/fileblob"
	"gocloud.dev/blob/gcsblob"
	"gocloud.dev/blob/s3blob"
	"gocloud.dev/gcerrors"
	"gocloud.dev/gcp"

	"github.com/galaxy-io/filament/connectors/delta/internal/deltalog"
)

// store is the bucket or directory the tables live in. Keys are relative to
// it.
type store struct {
	bucket *blob.Bucket
	// scheme and base spell a key as a URI: s3://bucket, gs://bucket, or a
	// local directory.
	scheme, base string
	// dir is the local directory behind bucket, or empty for object storage.
	dir string
}

var _ deltalog.Store = (*store)(nil)

// openStore opens the configured storage. A local directory must exist.
func openStore(ctx context.Context, cfg storageConfig) (*store, error) {
	switch cfg.kind {
	case storageS3:
		client, err := s3Client(ctx, cfg)
		if err != nil {
			return nil, err
		}
		bucket, err := s3blob.OpenBucket(ctx, client, cfg.bucket, nil)
		if err != nil {
			return nil, fmt.Errorf("open bucket %s: %w", cfg.bucket, err)
		}
		return &store{bucket: bucket, scheme: "s3://", base: cfg.bucket}, nil
	case storageGCS:
		creds, err := gcp.DefaultCredentials(ctx)
		if err != nil {
			return nil, fmt.Errorf("google application default credentials: %w", err)
		}
		client, err := gcp.NewHTTPClient(gcp.DefaultTransport(), gcp.CredentialsTokenSource(creds))
		if err != nil {
			return nil, err
		}
		bucket, err := gcsblob.OpenBucket(ctx, client, cfg.bucket, nil)
		if err != nil {
			return nil, fmt.Errorf("open bucket %s: %w", cfg.bucket, err)
		}
		return &store{bucket: bucket, scheme: "gs://", base: cfg.bucket}, nil
	case storageLocal:
		info, err := os.Stat(cfg.directory)
		if err != nil {
			return nil, fmt.Errorf("directory: %w", err)
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("directory %s is not a directory", cfg.directory)
		}
		// Temp files sit next to their targets so the final rename never
		// crosses a mount, and no attribute sidecar files are written.
		bucket, err := fileblob.OpenBucket(cfg.directory, &fileblob.Options{NoTempDir: true, Metadata: fileblob.MetadataDontWrite})
		if err != nil {
			return nil, fmt.Errorf("open directory %s: %w", cfg.directory, err)
		}
		return &store{bucket: bucket, scheme: "file://", base: filepath.ToSlash(cfg.directory), dir: cfg.directory}, nil
	default:
		return nil, fmt.Errorf("unsupported storage %q", cfg.kind)
	}
}

func s3Client(ctx context.Context, cfg storageConfig) (*s3.Client, error) {
	var opts []func(*awscfg.LoadOptions) error
	if cfg.region != "" {
		opts = append(opts, awscfg.WithRegion(cfg.region))
	}
	if cfg.authMethod == authIAMCredentials {
		opts = append(opts, awscfg.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(cfg.accessKeyID, cfg.secretAccessKey, cfg.sessionToken),
		))
	}
	awsCfg, err := awscfg.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}
	if awsCfg.Region == "" && cfg.endpoint != "" {
		// S3-compatible services sign with a region but rarely care which.
		awsCfg.Region = "us-east-1"
	}
	return s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		if cfg.endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.endpoint)
		}
		o.UsePathStyle = cfg.pathStyle
	}), nil
}

// URI spells a key as a location readers understand.
func (s *store) URI(key string) string {
	if key == "" {
		return s.scheme + s.base
	}
	return s.scheme + strings.TrimSuffix(s.base, "/") + "/" + key
}

// Get reads a whole object.
func (s *store) Get(ctx context.Context, key string) ([]byte, error) {
	data, err := s.bucket.ReadAll(ctx, key)
	if gcerrors.Code(err) == gcerrors.NotFound {
		return nil, fmt.Errorf("%s: %w", key, deltalog.ErrNotFound)
	}
	return data, err
}

// listAttempts is how often a listing of a local directory starts over when a
// file it found is gone by the time it is read.
const listAttempts = 5

// List returns every key under prefix.
func (s *store) List(ctx context.Context, prefix string) ([]string, error) {
	for attempt := 1; ; attempt++ {
		keys, err := s.list(ctx, prefix)
		// Another writer's temp file in a local directory can be linked to
		// its key and removed between the directory read and the stat of it.
		// The next listing sees what it became.
		if err != nil && s.dir != "" && gcerrors.Code(err) == gcerrors.NotFound && attempt < listAttempts {
			continue
		}
		return keys, err
	}
}

func (s *store) list(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	it := s.bucket.List(&blob.ListOptions{Prefix: prefix})
	for {
		obj, err := it.Next(ctx)
		if errors.Is(err, io.EOF) {
			return keys, nil
		}
		if err != nil {
			return nil, err
		}
		if !obj.IsDir {
			keys = append(keys, obj.Key)
		}
	}
}

// PutIfAbsent stores data unless key exists. Object storage does it with a
// conditional write. A local directory links a finished temp file to key,
// which fails when key exists.
func (s *store) PutIfAbsent(ctx context.Context, key string, data []byte) error {
	if s.dir != "" {
		return s.linkIfAbsent(key, data)
	}
	err := s.bucket.WriteAll(ctx, key, data, &blob.WriterOptions{IfNotExist: true, ContentType: "application/json"})
	switch {
	case err == nil:
		return nil
	case gcerrors.Code(err) == gcerrors.FailedPrecondition:
		return fmt.Errorf("%s: %w", key, deltalog.ErrExists)
	case conditionalConflict(s.bucket, err):
		return fmt.Errorf("%s: %w: %w", key, deltalog.ErrBusy, err)
	case gcerrors.Code(err) == gcerrors.PermissionDenied:
		return fmt.Errorf("%s: %w: %w", key, deltalog.ErrRejected, err)
	default:
		return err
	}
}

// conditionalConflict reports S3's answer to concurrent conditional writes of
// one key: this one stored nothing and may be retried. The other write may not
// have finished, so the key can still read as missing.
func conditionalConflict(bucket *blob.Bucket, err error) bool {
	var apiErr smithy.APIError
	return bucket.ErrorAs(err, &apiErr) && apiErr.ErrorCode() == "ConditionalRequestConflict"
}

func (s *store) linkIfAbsent(key string, data []byte) error {
	target := filepath.Join(s.dir, filepath.FromSlash(key))
	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return fmt.Errorf("%s: %w: %w", key, deltalog.ErrRejected, err)
	}
	tmp := filepath.Join(filepath.Dir(target), "."+filepath.Base(target)+"."+uuid.NewString()+".tmp")
	if err := writeSynced(tmp, data); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("%s: %w: %w", key, deltalog.ErrRejected, err)
	}
	defer func() { _ = os.Remove(tmp) }()
	err := os.Link(tmp, target)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrExist):
		return fmt.Errorf("%s: %w", key, deltalog.ErrExists)
	default:
		// A link is made whole or not at all.
		return fmt.Errorf("%s: %w: %w", key, deltalog.ErrRejected, err)
	}
}

func writeSynced(name string, data []byte) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// Create starts writing an object. It appears at Close, and cancelling ctx
// before then discards it.
func (s *store) Create(ctx context.Context, key string) (*blob.Writer, error) {
	return s.bucket.NewWriter(ctx, key, &blob.WriterOptions{ContentType: "application/octet-stream"})
}

// Delete removes an object. One already gone is not an error.
func (s *store) Delete(ctx context.Context, key string) error {
	err := s.bucket.Delete(ctx, key)
	if gcerrors.Code(err) == gcerrors.NotFound {
		return nil
	}
	return err
}

// Check reads one listing under prefix, which needs the credentials and
// bucket to work and writes nothing.
func (s *store) Check(ctx context.Context, prefix string) error {
	if prefix != "" {
		prefix = path.Clean(prefix) + "/"
	}
	_, err := s.bucket.List(&blob.ListOptions{Prefix: prefix}).Next(ctx)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// Close releases the bucket.
func (s *store) Close() error { return s.bucket.Close() }
