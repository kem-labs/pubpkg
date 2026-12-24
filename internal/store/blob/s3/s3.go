// Package s3 implements blob.Store on an S3-compatible object store: Amazon
// S3, MinIO, Ceph, Cloudflare R2, Google Cloud Storage's S3 interface and
// the like.
package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/kem-labs/pubpkg/internal/store/blob"
)

// Options configures a Store.
type Options struct {
	// Endpoint is the service's address: a URL such as
	// "https://s3.eu-central-1.amazonaws.com" or "http://minio:9000", or a
	// bare host, which means https. Empty means Amazon S3.
	Endpoint string
	// Region is the bucket's region. Empty means "us-east-1", which is also
	// what most other implementations expect.
	Region string
	Bucket string
	// Prefix is put before every key, so that one bucket can hold other
	// things too. It ends with "/" unless empty.
	Prefix string
	// AccessKeyID and SecretAccessKey sign the requests. When both are
	// empty the credentials come from the environment the AWS tools use:
	// AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, the shared credentials
	// file, or the role of the instance or pod.
	AccessKeyID     string
	SecretAccessKey string
	// PathStyle addresses the bucket as a path ("host/bucket/key") instead
	// of a host name ("bucket.host/key"). MinIO and most self-hosted
	// stores need it.
	PathStyle bool
	// PublicEndpoint, if set, is the address clients use to reach the
	// store, when it differs from Endpoint. Signed URLs point at it.
	PublicEndpoint string
	// Transport is used for requests; nil means the default.
	Transport http.RoundTripper
}

// partSize is how much of an object of unknown size is sent per request.
// It is also the memory one upload needs. Archives are far smaller than
// 10,000 parts of this size, which is the most S3 takes.
const partSize = 16 << 20

// Store is a blob.Store backed by a bucket.
type Store struct {
	client *minio.Client
	// signer builds the URLs handed to clients. It is client unless a
	// public endpoint is configured.
	signer *minio.Client
	bucket string
	prefix string
}

var (
	_ blob.Store  = (*Store)(nil)
	_ blob.Signer = (*Store)(nil)
)

func newClient(endpoint string, o Options) (*minio.Client, error) {
	host, secure := "s3.amazonaws.com", true
	if endpoint != "" {
		e := endpoint
		if !strings.Contains(e, "://") {
			e = "https://" + e
		}
		u, err := url.Parse(e)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("blob/s3: endpoint %q is not an http or https address", endpoint)
		}
		if strings.Trim(u.Path, "/") != "" || u.RawQuery != "" {
			return nil, fmt.Errorf("blob/s3: endpoint %q must not have a path; put the bucket in its own setting", endpoint)
		}
		host, secure = u.Host, u.Scheme == "https"
	}

	var creds *credentials.Credentials
	if o.AccessKeyID != "" || o.SecretAccessKey != "" {
		creds = credentials.NewStaticV4(o.AccessKeyID, o.SecretAccessKey, "")
	} else {
		creds = credentials.NewChainCredentials([]credentials.Provider{
			&credentials.EnvAWS{},
			&credentials.FileAWSCredentials{},
			&credentials.IAM{},
		})
	}
	lookup := minio.BucketLookupAuto
	if o.PathStyle {
		lookup = minio.BucketLookupPath
	}
	region := o.Region
	if region == "" {
		region = "us-east-1"
	}
	c, err := minio.New(host, &minio.Options{
		Creds:        creds,
		Secure:       secure,
		Region:       region, // set, so that no request is spent on looking it up
		BucketLookup: lookup,
		Transport:    o.Transport,
	})
	if err != nil {
		return nil, fmt.Errorf("blob/s3: %w", err)
	}
	return c, nil
}

// New returns a Store on the bucket that o names. It does not contact the
// service; Ping does.
func New(o Options) (*Store, error) {
	if o.Bucket == "" {
		return nil, errors.New("blob/s3: no bucket is configured")
	}
	prefix := strings.Trim(o.Prefix, "/")
	if prefix != "" {
		if err := blob.ValidateKey(prefix); err != nil {
			return nil, fmt.Errorf("blob/s3: prefix: %w", err)
		}
		prefix += "/"
	}
	client, err := newClient(o.Endpoint, o)
	if err != nil {
		return nil, err
	}
	signer := client
	if o.PublicEndpoint != "" && o.PublicEndpoint != o.Endpoint {
		if signer, err = newClient(o.PublicEndpoint, o); err != nil {
			return nil, err
		}
	}
	return &Store{client: client, signer: signer, bucket: o.Bucket, prefix: prefix}, nil
}

func (s *Store) object(key string) (string, error) {
	if err := blob.ValidateKey(key); err != nil {
		return "", err
	}
	return s.prefix + key, nil
}

// notFound reports whether err says that the object or the bucket does not
// exist.
func notFound(err error) bool {
	switch minio.ToErrorResponse(err).Code {
	case "NoSuchKey", "NotFound":
		return true
	}
	return minio.ToErrorResponse(err).StatusCode == http.StatusNotFound
}

func wrap(err error) error { return fmt.Errorf("blob/s3: %w", err) }

// Put uploads the object. The service makes it visible only once all of it
// has arrived, and an upload that fails part-way is abandoned.
func (s *Store) Put(ctx context.Context, key string, r io.Reader) (blob.Info, error) {
	name, err := s.object(key)
	if err != nil {
		return blob.Info{}, err
	}
	up, err := s.client.PutObject(ctx, s.bucket, name, r, -1, minio.PutObjectOptions{
		PartSize:    partSize,
		ContentType: "application/octet-stream",
	})
	if err != nil {
		return blob.Info{}, wrap(err)
	}
	mod := up.LastModified
	if mod.IsZero() {
		mod = time.Now()
	}
	return blob.Info{Key: key, Size: up.Size, ModTime: mod.UTC()}, nil
}

// Open implements blob.Store.
func (s *Store) Open(ctx context.Context, key string) (io.ReadCloser, blob.Info, error) {
	name, err := s.object(key)
	if err != nil {
		return nil, blob.Info{}, err
	}
	obj, err := s.client.GetObject(ctx, s.bucket, name, minio.GetObjectOptions{})
	if err != nil {
		return nil, blob.Info{}, wrap(err)
	}
	// The request is only sent now.
	st, err := obj.Stat()
	if err != nil {
		obj.Close()
		if notFound(err) {
			return nil, blob.Info{}, fmt.Errorf("%w: %s", blob.ErrNotFound, key)
		}
		return nil, blob.Info{}, wrap(err)
	}
	return obj, blob.Info{Key: key, Size: st.Size, ModTime: st.LastModified.UTC()}, nil
}

// Stat implements blob.Store.
func (s *Store) Stat(ctx context.Context, key string) (blob.Info, error) {
	name, err := s.object(key)
	if err != nil {
		return blob.Info{}, err
	}
	st, err := s.client.StatObject(ctx, s.bucket, name, minio.StatObjectOptions{})
	if err != nil {
		if notFound(err) {
			return blob.Info{}, fmt.Errorf("%w: %s", blob.ErrNotFound, key)
		}
		return blob.Info{}, wrap(err)
	}
	return blob.Info{Key: key, Size: st.Size, ModTime: st.LastModified.UTC()}, nil
}

// Delete implements blob.Store.
func (s *Store) Delete(ctx context.Context, key string) error {
	name, err := s.object(key)
	if err != nil {
		return err
	}
	if err := s.client.RemoveObject(ctx, s.bucket, name, minio.RemoveObjectOptions{}); err != nil && !notFound(err) {
		return wrap(err)
	}
	return nil
}

// Ping checks that the bucket exists and that the credentials may use it.
func (s *Store) Ping(ctx context.Context) error {
	ok, err := s.client.BucketExists(ctx, s.bucket)
	if err != nil {
		return wrap(err)
	}
	if !ok {
		return fmt.Errorf("blob/s3: bucket %q does not exist", s.bucket)
	}
	return nil
}

// SignedURL implements blob.Signer.
func (s *Store) SignedURL(ctx context.Context, key string, ttl time.Duration, filename string) (string, error) {
	name, err := s.object(key)
	if err != nil {
		return "", err
	}
	params := url.Values{}
	if filename != "" {
		params.Set("response-content-disposition", `attachment; filename="`+strings.NewReplacer(`"`, "", `\`, "").Replace(filename)+`"`)
		params.Set("response-content-type", "application/octet-stream")
	}
	u, err := s.signer.PresignedGetObject(ctx, s.bucket, name, ttl, params)
	if err != nil {
		return "", wrap(err)
	}
	return u.String(), nil
}

// List calls fn for every object, in key order. It backs backup.
func (s *Store) List(ctx context.Context, fn func(blob.Info) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: s.prefix, Recursive: true}) {
		if obj.Err != nil {
			return wrap(obj.Err)
		}
		key := strings.TrimPrefix(obj.Key, s.prefix)
		if blob.ValidateKey(key) != nil {
			continue // not one of ours
		}
		if err := fn(blob.Info{Key: key, Size: obj.Size, ModTime: obj.LastModified.UTC()}); err != nil {
			return err
		}
	}
	return nil
}
