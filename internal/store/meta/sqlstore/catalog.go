package sqlstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/kem-labs/pubpkg/internal/store/meta"
)

const day = 24 * time.Hour

// dayNumber is the number of days from the Unix epoch to t's UTC date.
func dayNumber(t time.Time) int64 { return t.UTC().Unix() / int64(day/time.Second) }

func fromDayNumber(n int64) time.Time { return time.Unix(n*int64(day/time.Second), 0).UTC() }

// ListPackageNames implements meta.Store.
func (s *Store) ListPackageNames(ctx context.Context) ([]string, error) {
	return s.names(ctx, `SELECT name FROM packages ORDER BY name`)
}

func (s *Store) names(ctx context.Context, query string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("meta/sqlstore: %w", err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, fmt.Errorf("meta/sqlstore: %w", err)
		}
		names = append(names, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("meta/sqlstore: %w", err)
	}
	return names, nil
}

// ListUnanalyzed implements meta.Store.
func (s *Store) ListUnanalyzed(ctx context.Context, limit int) ([]meta.Version, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+versionListColumns+` FROM versions WHERE NOT analyzed ORDER BY id LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("meta/sqlstore: %w", err)
	}
	defer rows.Close()
	var versions []meta.Version
	for rows.Next() {
		v, err := scanVersion(rows)
		if err != nil {
			return nil, fmt.Errorf("meta/sqlstore: %w", err)
		}
		versions = append(versions, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("meta/sqlstore: %w", err)
	}
	return versions, nil
}

// SetAnalysis implements meta.Store.
func (s *Store) SetAnalysis(ctx context.Context, pkg, canonical string, a meta.Analysis) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE versions SET example = ?, example_path = ?, license = ?, imports = ?, analyzed = ?
		 WHERE package = ? AND canonical = ?`,
		a.Example, a.ExamplePath, a.License, strings.Join(a.Imports, " "), true, pkg, canonical)
	if err != nil {
		return fmt.Errorf("meta/sqlstore: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: %s %s", meta.ErrNotFound, pkg, canonical)
	}
	return nil
}

func validTag(tag string) bool {
	return tag != "" && !strings.ContainsFunc(tag, unicode.IsSpace)
}

// PutIndex implements meta.Store.
func (s *Store) PutIndex(ctx context.Context, e meta.IndexEntry) error {
	if e.Package == "" || e.Latest == "" {
		return errors.Join(meta.ErrInvalid, errors.New("index entry needs a package and its latest version"))
	}
	tags := make([]string, 0, len(e.Tags))
	seen := map[string]bool{}
	for _, t := range e.Tags {
		if !validTag(t) {
			return errors.Join(meta.ErrInvalid, fmt.Errorf("tag %q is empty or contains a space", t))
		}
		if !seen[t] {
			seen[t] = true
			tags = append(tags, t)
		}
	}
	return s.write(ctx, func(tx *txn) error {
		if _, err := getPackage(ctx, tx, e.Package); err != nil {
			return err
		}
		var id int64
		err := tx.QueryRowContext(ctx,
			`INSERT INTO package_index (package, latest, description, license, published_at, version_count, tags)
			 VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (package) DO UPDATE SET latest = excluded.latest, description = excluded.description,
			   license = excluded.license, published_at = excluded.published_at,
			   version_count = excluded.version_count, tags = excluded.tags
			 RETURNING id`,
			e.Package, e.Latest, e.Description, e.License, e.PublishedAt.UnixMicro(), e.VersionCount,
			strings.Join(tags, " ")).Scan(&id)
		if err != nil {
			return fmt.Errorf("meta/sqlstore: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM package_tags WHERE package = ?`, e.Package); err != nil {
			return fmt.Errorf("meta/sqlstore: %w", err)
		}
		for _, t := range tags {
			if _, err := tx.ExecContext(ctx, `INSERT INTO package_tags (tag, package) VALUES (?, ?)`, t, e.Package); err != nil {
				return fmt.Errorf("meta/sqlstore: %w", err)
			}
		}
		if err := indexText(ctx, tx, id, e); err != nil {
			return fmt.Errorf("meta/sqlstore: %w", err)
		}
		return nil
	})
}

// words splits text into the words that the search index holds: runs of
// letters and digits, in lower case.
func words(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// likeEscape makes s match itself in a LIKE pattern with ESCAPE '\'.
var likeEscape = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// SearchIndex implements meta.Store.
func (s *Store) SearchIndex(ctx context.Context, q meta.IndexQuery) ([]string, error) {
	var (
		query strings.Builder
		args  []any
	)
	query.WriteString(`SELECT i.package FROM package_index i JOIN packages p ON p.name = i.package`)

	// Every word must match as a prefix of a word of the name, the
	// description or the README. A name also matches if it contains the
	// text as written, which finds "bloc" in "flutterbloc".
	ws := words(q.Text)
	text := strings.ToLower(strings.TrimSpace(q.Text))
	if len(ws) > 0 {
		join, joinArgs := s.d.textMatch(ws)
		query.WriteString(join)
		args = append(args, joinArgs...)
	}
	if q.Sort == meta.SortDownloads {
		query.WriteString(` LEFT JOIN (SELECT package, CAST(SUM(count) AS BIGINT) AS n FROM downloads WHERE day >= ?
			GROUP BY package) d ON d.package = i.package`)
		args = append(args, dayNumber(q.DownloadsSince))
	}

	query.WriteString(` WHERE 1 = 1`)
	if len(ws) > 0 {
		query.WriteString(` AND (f.rowid IS NOT NULL OR i.package ` + s.d.like + ` ? ESCAPE '\')`)
		args = append(args, "%"+likeEscape.Replace(text)+"%")
	} else if text != "" {
		// Text without a letter or a digit matches nothing.
		query.WriteString(` AND 1 = 0`)
	}
	for _, t := range q.Tags {
		query.WriteString(` AND i.package IN (SELECT package FROM package_tags WHERE tag = ?)`)
		args = append(args, t)
	}

	switch q.Sort {
	case meta.SortUpdated:
		query.WriteString(` ORDER BY i.published_at DESC, i.package`)
	case meta.SortCreated:
		query.WriteString(` ORDER BY p.created_at DESC, i.package`)
	case meta.SortDownloads:
		query.WriteString(` ORDER BY COALESCE(d.n, 0) DESC, i.package`)
	default:
		if len(ws) > 0 {
			// An exact name first, then names that start with the text,
			// then the best text match. bm25 is smaller for a better match.
			query.WriteString(` ORDER BY i.package = ? DESC, i.package ` + s.d.like + ` ? ESCAPE '\' DESC,
				COALESCE(f.score, 0), i.package`)
			args = append(args, text, likeEscape.Replace(text)+"%")
		} else {
			query.WriteString(` ORDER BY i.package`)
		}
	}
	return s.names(ctx, query.String(), args...)
}

// GetIndex implements meta.Store.
func (s *Store) GetIndex(ctx context.Context, names []string) (map[string]meta.IndexEntry, error) {
	out := make(map[string]meta.IndexEntry, len(names))
	// SQLite limits the number of parameters of a statement.
	for len(names) > 0 {
		chunk := names[:min(len(names), 500)]
		names = names[len(chunk):]
		args := make([]any, len(chunk))
		for i, n := range chunk {
			args[i] = n
		}
		rows, err := s.db.QueryContext(ctx,
			`SELECT i.package, i.latest, i.description, i.license, i.published_at, i.version_count, i.tags, p.created_at
			 FROM package_index i JOIN packages p ON p.name = i.package
			 WHERE i.package IN (?`+strings.Repeat(", ?", len(chunk)-1)+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("meta/sqlstore: %w", err)
		}
		for rows.Next() {
			var (
				e                  meta.IndexEntry
				tags               string
				published, created int64
			)
			if err := rows.Scan(&e.Package, &e.Latest, &e.Description, &e.License, &published,
				&e.VersionCount, &tags, &created); err != nil {
				rows.Close()
				return nil, fmt.Errorf("meta/sqlstore: %w", err)
			}
			e.Tags = strings.Fields(tags)
			e.PublishedAt, e.CreatedAt = fromMicro(published), fromMicro(created)
			out[e.Package] = e
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("meta/sqlstore: %w", err)
		}
	}
	return out, nil
}

// AddDownloads implements meta.Store.
func (s *Store) AddDownloads(ctx context.Context, downloads []meta.Download) error {
	if len(downloads) == 0 {
		return nil
	}
	return s.write(ctx, func(tx *txn) error {
		for _, d := range downloads {
			if d.Package == "" || d.Version == "" || d.Count <= 0 {
				return errors.Join(meta.ErrInvalid, errors.New("a download needs a package, a version and a positive count"))
			}
			_, err := tx.ExecContext(ctx,
				`INSERT INTO downloads (package, day, version, count) VALUES (?, ?, ?, ?)
				 ON CONFLICT (package, day, version) DO UPDATE SET count = downloads.count + excluded.count`,
				d.Package, dayNumber(d.Day), d.Version, d.Count)
			if err != nil {
				return fmt.Errorf("meta/sqlstore: %w", err)
			}
		}
		return nil
	})
}

// DownloadTotals implements meta.Store.
func (s *Store) DownloadTotals(ctx context.Context, names []string, since time.Time) (map[string]int64, error) {
	out := make(map[string]int64, len(names))
	for len(names) > 0 {
		chunk := names[:min(len(names), 500)]
		names = names[len(chunk):]
		args := make([]any, 0, len(chunk)+1)
		args = append(args, dayNumber(since))
		for _, n := range chunk {
			args = append(args, n)
		}
		rows, err := s.db.QueryContext(ctx,
			`SELECT package, CAST(SUM(count) AS BIGINT) FROM downloads
			 WHERE day >= ? AND package IN (?`+strings.Repeat(", ?", len(chunk)-1)+`) GROUP BY package`, args...)
		if err != nil {
			return nil, fmt.Errorf("meta/sqlstore: %w", err)
		}
		for rows.Next() {
			var (
				name string
				n    int64
			)
			if err := rows.Scan(&name, &n); err != nil {
				rows.Close()
				return nil, fmt.Errorf("meta/sqlstore: %w", err)
			}
			out[name] = n
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("meta/sqlstore: %w", err)
		}
	}
	return out, nil
}

// DailyDownloads implements meta.Store.
func (s *Store) DailyDownloads(ctx context.Context, pkg string, since time.Time) ([]meta.DayCount, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT day, CAST(SUM(count) AS BIGINT) FROM downloads WHERE package = ? AND day >= ? GROUP BY day ORDER BY day`,
		pkg, dayNumber(since))
	if err != nil {
		return nil, fmt.Errorf("meta/sqlstore: %w", err)
	}
	defer rows.Close()
	var out []meta.DayCount
	for rows.Next() {
		var d, n int64
		if err := rows.Scan(&d, &n); err != nil {
			return nil, fmt.Errorf("meta/sqlstore: %w", err)
		}
		out = append(out, meta.DayCount{Day: fromDayNumber(d), Count: n})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("meta/sqlstore: %w", err)
	}
	return out, nil
}

// indexText stores the text that search matches for the index row id.
func indexText(ctx context.Context, tx *txn, id int64, e meta.IndexEntry) error {
	if tx.d.fullText == "tsvector" {
		// The words are split here, as SQLite's tokenizer splits them, so
		// that both databases find the same packages. A tsvector holds at
		// most 1 MiB, which bounds how much of a README is searchable.
		_, err := tx.ExecContext(ctx,
			`UPDATE package_index SET search =
			   setweight(to_tsvector('simple', ?), 'A') ||
			   setweight(to_tsvector('simple', ?), 'B') ||
			   setweight(to_tsvector('simple', ?), 'C')
			 WHERE id = ?`,
			searchText(e.Package, 1<<10), searchText(e.Description, 16<<10), searchText(e.Readme, 256<<10), id)
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM package_fts WHERE rowid = ?`, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO package_fts (rowid, package, description, readme) VALUES (?, ?, ?, ?)`,
		id, e.Package, e.Description, e.Readme)
	return err
}

// searchText is the words of text joined by spaces, cut to about limit bytes.
func searchText(text string, limit int) string {
	var b strings.Builder
	for _, w := range words(text) {
		if len(w) > 64 {
			continue // not a word anyone searches for
		}
		if b.Len()+len(w)+1 > limit {
			break
		}
		b.WriteString(w)
		b.WriteByte(' ')
	}
	return b.String()
}

// textMatch is a join that yields, as f.rowid and f.score, the index rows
// in which every word in ws starts a word of the name, the description or
// the README. A smaller score is a better match; the name counts for most.
func (d *dialect) textMatch(ws []string) (join string, args []any) {
	quoted := make([]string, len(ws))
	if d.fullText == "tsvector" {
		for i, w := range ws {
			quoted[i] = `'` + w + `':*`
		}
		q := strings.Join(quoted, " & ")
		return ` LEFT JOIN (SELECT id AS rowid, -ts_rank('{0.01, 0.1, 0.4, 1}', search, to_tsquery('simple', ?)) AS score
			FROM package_index WHERE search @@ to_tsquery('simple', ?)) f ON f.rowid = i.id`, []any{q, q}
	}
	for i, w := range ws {
		quoted[i] = `"` + w + `"*`
	}
	return ` LEFT JOIN (SELECT rowid, bm25(package_fts, 10.0, 4.0, 1.0) AS score
			FROM package_fts WHERE package_fts MATCH ?) f ON f.rowid = i.id`, []any{strings.Join(quoted, " ")}
}
