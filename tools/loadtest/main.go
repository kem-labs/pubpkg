// Command loadtest fills a pubpkg server with packages and then reads from
// it the way many clients running "dart pub get" would, and reports how the
// server kept up. Point it at a server made for the purpose: it publishes
// packages named load_NNNN.
//
//	PUBPKG_TOKEN=... go run ./tools/loadtest --server http://127.0.0.1:4000
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"mime/multipart"
	"net/http"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kem-labs/pubpkg/internal/archive/archivetest"
)

func main() {
	server := flag.String("server", "http://127.0.0.1:4000", "the server's address")
	packages := flag.Int("packages", 200, "how many packages to publish")
	versions := flag.Int("versions", 5, "how many versions of each")
	duration := flag.Duration("duration", 20*time.Second, "how long to read for")
	clients := flag.Int("clients", 64, "how many clients read at once")
	publishers := flag.Int("publishers", 8, "how many clients publish at once")
	flag.Parse()
	token := os.Getenv("PUBPKG_TOKEN")
	if token == "" {
		fmt.Fprintln(os.Stderr, "loadtest: set PUBPKG_TOKEN to a token with the publish scope")
		os.Exit(2)
	}
	client := &http.Client{
		Timeout:       60 * time.Second,
		Transport:     &http.Transport{MaxIdleConnsPerHost: *clients + *publishers, MaxConnsPerHost: 0},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	do := func(method, url string, body io.Reader, contentType string) (int, []byte, http.Header, error) {
		req, err := http.NewRequest(method, url, body)
		if err != nil {
			return 0, nil, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		res, err := client.Do(req)
		if err != nil {
			return 0, nil, nil, err
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		return res.StatusCode, raw, res.Header, err
	}

	// Publishing.
	type job struct{ name, version string }
	jobs := make(chan job)
	var published, publishFailed atomic.Int64
	var publishTimes durations
	var wg sync.WaitGroup
	start := time.Now()
	for range *publishers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				t0 := time.Now()
				err := publish(do, *server, j.name, j.version)
				if err != nil {
					if publishFailed.Add(1) <= 3 {
						fmt.Fprintf(os.Stderr, "publishing %s %s: %v\n", j.name, j.version, err)
					}
					continue
				}
				publishTimes.add(time.Since(t0))
				published.Add(1)
			}
		}()
	}
	names := make([]string, *packages)
	for i := range names {
		names[i] = fmt.Sprintf("load_%04d", i)
	}
	// Versions of one package go in order; packages go in parallel.
	for v := range *versions {
		for _, n := range names {
			jobs <- job{n, fmt.Sprintf("1.%d.0", v)}
		}
	}
	close(jobs)
	wg.Wait()
	took := time.Since(start)
	fmt.Printf("published %d versions of %d packages in %s (%.0f per second), %d failed\n",
		published.Load(), *packages, took.Round(time.Millisecond), float64(published.Load())/took.Seconds(), publishFailed.Load())
	fmt.Printf("  publish: %s\n", publishTimes.summary())
	if published.Load() == 0 {
		os.Exit(1)
	}

	// Reading: mostly version listings, some downloads, as pub get does.
	ctx, cancel := context.WithTimeout(context.Background(), *duration)
	defer cancel()
	var listTimes, downloadTimes durations
	var failed, bytesRead atomic.Int64
	start = time.Now()
	for range *clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				name := names[rand.IntN(len(names))]
				t0 := time.Now()
				if rand.IntN(5) == 0 {
					url := fmt.Sprintf("%s/packages/%s/versions/1.%d.0.tar.gz", *server, name, rand.IntN(*versions))
					code, raw, _, err := do("GET", url, nil, "")
					if err != nil || code != 200 {
						failed.Add(1)
						continue
					}
					bytesRead.Add(int64(len(raw)))
					downloadTimes.add(time.Since(t0))
					continue
				}
				code, raw, _, err := do("GET", *server+"/api/packages/"+name, nil, "")
				if err != nil || code != 200 {
					failed.Add(1)
					continue
				}
				bytesRead.Add(int64(len(raw)))
				listTimes.add(time.Since(t0))
			}
		}()
	}
	wg.Wait()
	took = time.Since(start)
	total := listTimes.count() + downloadTimes.count()
	fmt.Printf("read for %s with %d clients: %d requests (%.0f per second), %d failed, %.1f MiB\n",
		took.Round(time.Millisecond), *clients, total, float64(total)/took.Seconds(), failed.Load(), float64(bytesRead.Load())/(1<<20))
	fmt.Printf("  listing:  %s\n", listTimes.summary())
	fmt.Printf("  download: %s\n", downloadTimes.summary())
	if failed.Load() > 0 || publishFailed.Load() > 0 {
		os.Exit(1)
	}
}

type doer func(method, url string, body io.Reader, contentType string) (int, []byte, http.Header, error)

// publish runs the three steps of the upload flow.
func publish(do doer, server, name, version string) error {
	code, raw, _, err := do("GET", server+"/api/packages/versions/new", nil, "")
	if err != nil || code != 200 {
		return fmt.Errorf("starting: %d %s %v", code, raw, err)
	}
	var startInfo struct{ URL string }
	if err := json.Unmarshal(raw, &startInfo); err != nil {
		return err
	}
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	part, _ := mw.CreateFormFile("file", "package.tar.gz")
	part.Write(archivetest.Package(name, version))
	mw.Close()
	code, raw, header, err := do("POST", startInfo.URL, &form, mw.FormDataContentType())
	if err != nil || code != http.StatusNoContent {
		return fmt.Errorf("uploading: %d %s %v", code, raw, err)
	}
	code, raw, _, err = do("GET", header.Get("Location"), nil, "")
	if err != nil || code != 200 {
		return fmt.Errorf("finishing: %d %s %v", code, raw, err)
	}
	return nil
}

// durations collects how long requests took.
type durations struct {
	mu sync.Mutex
	d  []time.Duration
}

func (d *durations) add(v time.Duration) {
	d.mu.Lock()
	d.d = append(d.d, v)
	d.mu.Unlock()
}

func (d *durations) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.d)
}

func (d *durations) summary() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.d) == 0 {
		return "none"
	}
	sort.Slice(d.d, func(i, j int) bool { return d.d[i] < d.d[j] })
	at := func(q float64) time.Duration {
		return d.d[min(len(d.d)-1, int(q*float64(len(d.d))))].Round(10 * time.Microsecond)
	}
	return fmt.Sprintf("%d requests, median %s, 95%% %s, 99%% %s, slowest %s", len(d.d), at(0.5), at(0.95), at(0.99), d.d[len(d.d)-1].Round(10*time.Microsecond))
}
