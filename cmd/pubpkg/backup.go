package main

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kem-labs/pubpkg/internal/config"
	"github.com/kem-labs/pubpkg/internal/store/blob"
	"github.com/kem-labs/pubpkg/internal/store/meta/sqlstore"
	"github.com/kem-labs/pubpkg/internal/version"
)

const backupUsage = `Copy the server's data into one file.

Usage:
  pubpkg backup [flags] FILE

The file is a tar archive holding a consistent copy of the SQLite database
and every stored archive. It can be made while the server is running. Write
"-" as FILE to send it to standard output.

With PostgreSQL the database is not in the file: back it up with pg_dump, and
pass --storage-only here to copy the archives. With S3 storage that has its
own replication or versioning, --database-only copies just the database.

The file holds password hashes and token hashes. Keep it as safe as the data
directory itself.
`

const restoreUsage = `Restore the server's data from a file made by "pubpkg backup".

Usage:
  pubpkg restore [flags] FILE

Stop the server first. The database file must not exist and blob storage must
be empty: restore never overwrites data. Write "-" as FILE to read standard
input.
`

// The layout of a backup file. Format changes when a file made by a newer
// pubpkg could not be read by this one.
const (
	backupFormat   = 1
	backupManifest = "manifest.json"
	backupDatabase = "database/pubpkg.db"
	backupBlobs    = "blobs/"
)

type manifest struct {
	Format   int       `json:"format"`
	Version  string    `json:"pubpkg_version"`
	Created  time.Time `json:"created"`
	Database string    `json:"database"` // "sqlite", or "" when not included
	Storage  bool      `json:"storage"`  // whether the archives are included
}

func (c *cli) backup(ctx context.Context, args []string) int {
	const cmd = "pubpkg backup"
	fl, configFile := c.flagSet(cmd, cmd+" [flags] FILE")
	storageOnly := fl.Bool("storage-only", false, "copy the archives and not the database")
	databaseOnly := fl.Bool("database-only", false, "copy the database and not the archives")
	if len(args) > 0 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		fmt.Fprint(c.stdout, backupUsage)
		return 0
	}
	if ok, code := parse(fl, args); !ok {
		return code
	}
	if fl.NArg() != 1 || (*storageOnly && *databaseOnly) {
		fmt.Fprint(c.stderr, backupUsage)
		return 2
	}
	cfg, ok := c.loadConfig(*configFile)
	if !ok {
		return 2
	}
	if cfg.Database.Driver != "sqlite" && !*storageOnly {
		fmt.Fprintf(c.stderr, "%s: the database is PostgreSQL, which this command does not copy. Back it up with pg_dump, and run this command with --storage-only for the archives.\n", cmd)
		return 2
	}

	out, target := c.stdout, fl.Arg(0)
	var file *os.File
	if target != "-" {
		// Never over an existing file: an interrupted backup must not have
		// destroyed the previous one.
		f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			fmt.Fprintf(c.stderr, "%s: %v\n", cmd, err)
			return 1
		}
		file, out = f, f
	}
	stats, err := writeBackup(ctx, cfg, out, !*storageOnly, !*databaseOnly)
	if file != nil {
		if cerr := file.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(target)
		}
	}
	if err != nil {
		fmt.Fprintf(c.stderr, "%s: %v\n", cmd, err)
		return 1
	}
	fmt.Fprintf(c.stderr, "Backed up %s: %s.\n", target, stats)
	return 0
}

type backupStats struct {
	database     bool
	blobs        int
	bytes        int64
	missingBlobs int
}

func (s backupStats) String() string {
	parts := []string{}
	if s.database {
		parts = append(parts, "the database")
	}
	parts = append(parts, fmt.Sprintf("%d archive(s), %s", s.blobs, humanSize(s.bytes)))
	return strings.Join(parts, " and ")
}

func writeBackup(ctx context.Context, cfg config.Config, out io.Writer, withDatabase, withStorage bool) (backupStats, error) {
	var stats backupStats
	tw := tar.NewWriter(out)
	now := time.Now().UTC()

	m := manifest{Format: backupFormat, Version: version.String(), Created: now.Truncate(time.Second), Storage: withStorage}
	if withDatabase {
		m.Database = "sqlite"
	}
	head, _ := json.MarshalIndent(m, "", "  ")
	if err := tw.WriteHeader(&tar.Header{Name: backupManifest, Mode: 0o600, Size: int64(len(head)), ModTime: now}); err != nil {
		return stats, err
	}
	if _, err := tw.Write(head); err != nil {
		return stats, err
	}

	if withDatabase {
		// The database is copied first. An archive published while the
		// rest is being written is then in the file without its record,
		// which is harmless; the other way round would not be.
		store, err := sqlstore.OpenSQLite(ctx, cfg.Database.Path)
		if err != nil {
			return stats, err
		}
		dir, err := os.MkdirTemp(filepath.Dir(cfg.Database.Path), ".backup-*")
		if err != nil {
			store.Close()
			return stats, err
		}
		defer os.RemoveAll(dir)
		copyPath := filepath.Join(dir, "pubpkg.db")
		err = store.Snapshot(ctx, copyPath)
		store.Close()
		if err != nil {
			return stats, err
		}
		f, err := os.Open(copyPath)
		if err != nil {
			return stats, err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return stats, err
		}
		if err := tw.WriteHeader(&tar.Header{Name: backupDatabase, Mode: 0o600, Size: st.Size(), ModTime: now}); err != nil {
			return stats, err
		}
		if _, err := io.Copy(tw, f); err != nil {
			return stats, err
		}
		stats.database = true
	}

	if withStorage {
		blobs, err := openBlobs(cfg)
		if err != nil {
			return stats, err
		}
		lister, ok := blobs.(blob.Lister)
		if !ok {
			return stats, errors.New("this kind of blob storage cannot be listed, so it cannot be backed up")
		}
		err = lister.List(ctx, func(info blob.Info) error {
			rc, got, err := blobs.Open(ctx, info.Key)
			if errors.Is(err, blob.ErrNotFound) {
				return nil // deleted since it was listed
			}
			if err != nil {
				return err
			}
			defer rc.Close()
			if err := tw.WriteHeader(&tar.Header{Name: backupBlobs + info.Key, Mode: 0o600, Size: got.Size, ModTime: got.ModTime}); err != nil {
				return err
			}
			n, err := io.Copy(tw, rc)
			if err != nil {
				return fmt.Errorf("copying %s: %w", info.Key, err)
			}
			stats.blobs++
			stats.bytes += n
			return nil
		})
		if err != nil {
			return stats, err
		}
	}
	return stats, tw.Close()
}

func (c *cli) restore(ctx context.Context, args []string) int {
	const cmd = "pubpkg restore"
	fl, configFile := c.flagSet(cmd, cmd+" [flags] FILE")
	if len(args) > 0 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help") {
		fmt.Fprint(c.stdout, restoreUsage)
		return 0
	}
	if ok, code := parse(fl, args); !ok {
		return code
	}
	if fl.NArg() != 1 {
		fmt.Fprint(c.stderr, restoreUsage)
		return 2
	}
	cfg, ok := c.loadConfig(*configFile)
	if !ok {
		return 2
	}
	in := c.stdin
	if fl.Arg(0) != "-" {
		f, err := os.Open(fl.Arg(0))
		if err != nil {
			fmt.Fprintf(c.stderr, "%s: %v\n", cmd, err)
			return 1
		}
		defer f.Close()
		in = f
	}
	if in == nil {
		fmt.Fprintf(c.stderr, "%s: there is nothing to read on standard input\n", cmd)
		return 2
	}
	stats, err := readBackup(ctx, cfg, in)
	if err != nil {
		fmt.Fprintf(c.stderr, "%s: %v\n", cmd, err)
		return 1
	}
	fmt.Fprintf(c.stderr, "Restored %s.\n", stats)
	if stats.missingBlobs > 0 {
		fmt.Fprintf(c.stderr, "Warning: the archives of %d version(s) are not in storage. Those versions are listed but cannot be downloaded.\n", stats.missingBlobs)
	}
	return 0
}

func readBackup(ctx context.Context, cfg config.Config, in io.Reader) (backupStats, error) {
	var stats backupStats
	tr := tar.NewReader(in)
	hdr, err := tr.Next()
	if err != nil || hdr.Name != backupManifest {
		return stats, errors.New(`this is not a file made by "pubpkg backup"`)
	}
	var m manifest
	if err := json.NewDecoder(io.LimitReader(tr, 1<<20)).Decode(&m); err != nil {
		return stats, fmt.Errorf("reading the backup's manifest: %w", err)
	}
	if m.Format != backupFormat {
		return stats, fmt.Errorf("the backup has format %d, made by pubpkg %s; this pubpkg reads format %d", m.Format, m.Version, backupFormat)
	}

	// Nothing is touched before it is known that nothing is in the way.
	if m.Database != "" {
		if cfg.Database.Driver != "sqlite" {
			return stats, errors.New("the backup holds a SQLite database, but database.driver is not sqlite")
		}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if _, err := os.Stat(cfg.Database.Path + suffix); err == nil {
				return stats, fmt.Errorf("%s exists; restore does not overwrite a database. Move it away first", cfg.Database.Path+suffix)
			} else if !errors.Is(err, os.ErrNotExist) {
				return stats, err
			}
		}
	}
	var blobs blob.Store
	if m.Storage {
		if blobs, err = openBlobs(cfg); err != nil {
			return stats, err
		}
		lister, ok := blobs.(blob.Lister)
		if !ok {
			return stats, errors.New("this kind of blob storage cannot be listed, so it cannot be checked to be empty")
		}
		errFound := errors.New("found")
		if err := lister.List(ctx, func(blob.Info) error { return errFound }); errors.Is(err, errFound) {
			return stats, errors.New("blob storage is not empty; restore does not add to existing data. Point storage at an empty directory or prefix first")
		} else if err != nil {
			return stats, err
		}
	}

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return stats, fmt.Errorf("reading the backup: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		switch key, isBlob := strings.CutPrefix(hdr.Name, backupBlobs); {
		case hdr.Name == backupDatabase && m.Database != "":
			if err := restoreDatabase(cfg.Database.Path, tr); err != nil {
				return stats, err
			}
			stats.database = true
		case isBlob && blobs != nil:
			// Put checks the key, so an entry cannot name a place outside
			// storage.
			info, err := blobs.Put(ctx, key, tr)
			if err != nil {
				return stats, fmt.Errorf("restoring %s: %w", key, err)
			}
			if info.Size != hdr.Size {
				return stats, fmt.Errorf("restoring %s: the backup is cut short", key)
			}
			stats.blobs++
			stats.bytes += info.Size
		}
	}
	if m.Database != "" && !stats.database {
		return stats, errors.New("the backup's manifest lists a database, but the file does not hold one; it is incomplete")
	}

	// Open the restored database as the server will, which also brings an
	// older one up to date, and check that what it lists can be served.
	if stats.database || m.Storage {
		store, err := openMeta(ctx, cfg)
		if err != nil {
			return stats, fmt.Errorf("opening the restored database: %w", err)
		}
		defer store.Close()
		if blobs == nil {
			if blobs, err = openBlobs(cfg); err != nil {
				return stats, err
			}
		}
		names, err := store.ListPackageNames(ctx)
		if err != nil {
			return stats, err
		}
		for _, name := range names {
			versions, err := store.ListVersions(ctx, name)
			if err != nil {
				return stats, err
			}
			for _, v := range versions {
				if _, err := blobs.Stat(ctx, v.ArchiveKey); errors.Is(err, blob.ErrNotFound) {
					stats.missingBlobs++
				} else if err != nil {
					return stats, err
				}
			}
		}
	}
	return stats, nil
}

// restoreDatabase writes the database file. It is written under another
// name and renamed, so that a restore that is interrupted leaves no file
// that looks like a database.
func restoreDatabase(path string, r io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".restore-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, r); err != nil {
		tmp.Close()
		return fmt.Errorf("restoring the database: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o640); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
