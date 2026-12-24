package main

import (
	"context"
	"fmt"

	"github.com/kem-labs/pubpkg/internal/config"
	"github.com/kem-labs/pubpkg/internal/store/blob"
	"github.com/kem-labs/pubpkg/internal/store/blob/fs"
	"github.com/kem-labs/pubpkg/internal/store/blob/s3"
	"github.com/kem-labs/pubpkg/internal/store/meta/sqlstore"
)

// openMeta opens the metadata store the configuration names and brings its
// schema up to date.
func openMeta(ctx context.Context, cfg config.Config) (*sqlstore.Store, error) {
	switch cfg.Database.Driver {
	case "postgres":
		return sqlstore.OpenPostgres(ctx, cfg.Database.URL, sqlstore.PostgresOptions{MaxOpenConns: cfg.Database.MaxOpenConns})
	case "sqlite":
		return sqlstore.OpenSQLite(ctx, cfg.Database.Path)
	}
	return nil, fmt.Errorf("unknown database driver %q", cfg.Database.Driver)
}

// openBlobs opens the blob store the configuration names. It does not check
// that an S3 bucket is reachable; the store's Ping does.
func openBlobs(cfg config.Config) (blob.Store, error) {
	switch cfg.Storage.Driver {
	case "s3":
		o := cfg.Storage.S3
		return s3.New(s3.Options{
			Endpoint: o.Endpoint, Region: o.Region, Bucket: o.Bucket, Prefix: o.Prefix,
			AccessKeyID: o.AccessKeyID, SecretAccessKey: o.SecretAccessKey, PathStyle: o.PathStyle,
			PublicEndpoint: o.PublicEndpoint,
		})
	case "fs":
		return fs.New(cfg.Storage.Path)
	}
	return nil, fmt.Errorf("unknown storage driver %q", cfg.Storage.Driver)
}
