package providerpin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// maxBodyBytes bounds any registry or SHA256SUMS reply.
	maxBodyBytes = 8 << 20
	// maxRedirects bounds the redirects followed for one request.
	maxRedirects = 10
)

// Fetcher returns the body of an HTTPS URL.
type Fetcher func(url string) ([]byte, error)

// HTTPSFetcher returns a Fetcher that only speaks HTTPS (redirects included) and gives up after timeout.
func HTTPSFetcher(timeout time.Duration) Fetcher {
	return HTTPSFetcherWithClient(&http.Client{Timeout: timeout})
}

// HTTPSFetcherWithClient is HTTPSFetcher over a caller-supplied client (its transport and timeout are kept; the
// redirect policy is replaced by one that follows at most maxRedirects HTTPS redirects).
func HTTPSFetcherWithClient(base *http.Client) Fetcher {
	client := *base
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("stopped after %d redirects", maxRedirects)
		}
		if req.URL.Scheme != "https" {
			return fmt.Errorf("refusing redirect to non-HTTPS URL %s", req.URL)
		}
		return nil
	}
	return func(url string) ([]byte, error) {
		if !strings.HasPrefix(url, "https://") {
			return nil, fmt.Errorf("refusing non-HTTPS URL %s", url)
		}
		response, err := client.Get(url)
		if err != nil {
			return nil, fmt.Errorf("fetching %s failed: %w", url, err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("fetching %s failed: HTTP %d", url, response.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(response.Body, maxBodyBytes+1))
		if err != nil {
			return nil, fmt.Errorf("reading %s failed: %w", url, err)
		}
		if len(body) > maxBodyBytes {
			return nil, fmt.Errorf("fetching %s failed: body exceeds %d bytes", url, maxBodyBytes)
		}
		return body, nil
	}
}

// SHA256SumsURL is the official SHA256SUMS location: releases.hashicorp.com for hashicorp
// providers, the GitHub release otherwise.
func SHA256SumsURL(address, version string) string {
	parts := strings.SplitN(address, "/", 2)
	namespace, name := parts[0], parts[1]
	sums := fmt.Sprintf("terraform-provider-%s_%s_SHA256SUMS", name, version)
	if namespace == "hashicorp" {
		return fmt.Sprintf("https://releases.hashicorp.com/terraform-provider-%s/%s/%s", name, version, sums)
	}
	return fmt.Sprintf("https://github.com/%s/terraform-provider-%s/releases/download/v%s/%s", namespace, name, version, sums)
}

func publishedAt(address, version string, fetch Fetcher) (string, error) {
	url := fmt.Sprintf("https://registry.terraform.io/v2/providers/%s?include=provider-versions", address)
	body, err := fetch(url)
	if err != nil {
		return "", err
	}
	var reply struct {
		Included []struct {
			Type       string `json:"type"`
			Attributes struct {
				Version     string `json:"version"`
				PublishedAt string `json:"published-at"`
			} `json:"attributes"`
		} `json:"included"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		return "", fmt.Errorf("registry reply from %s is not a provider-versions document: %w", url, err)
	}
	for _, item := range reply.Included {
		if item.Type == "provider-versions" && item.Attributes.Version == version {
			return item.Attributes.PublishedAt, nil
		}
	}
	return "", fmt.Errorf("registry does not list %s %s (%s); check the lock file", address, version, url)
}

func officialSums(url string, fetch Fetcher) (map[string]string, error) {
	body, err := fetch(url)
	if err != nil {
		return nil, err
	}
	sums := map[string]string{}
	for _, line := range strings.Split(string(body), "\n") {
		digest, filename, found := strings.Cut(line, "  ")
		if found && strings.TrimSpace(filename) != "" {
			sums[strings.TrimSpace(filename)] = strings.TrimSpace(digest)
		}
	}
	if len(sums) == 0 {
		return nil, fmt.Errorf("%s lists no files", url)
	}
	return sums, nil
}

// Refresh rebuilds the table for every provider version the lock files under root record (online).
func Refresh(root, tablePath string, fetch Fetcher) error {
	_, cutoff, err := LoadTable(tablePath)
	if err != nil {
		return err
	}
	dirs, err := walkDirs(root)
	if err != nil {
		return err
	}
	wanted := map[[2]string]bool{}
	for _, dir := range dirs {
		raw, err := os.ReadFile(filepath.Join(dir, LockName))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		locked, err := parseLock(string(raw))
		if err != nil {
			return fmt.Errorf("%s: %w", filepath.Join(dir, LockName), err)
		}
		for address, entry := range locked {
			wanted[[2]string{address, entry.version}] = true
		}
	}
	if len(wanted) == 0 {
		return fmt.Errorf("no %s files found under %s; nothing to refresh the table from", LockName, root)
	}
	keys := make([][2]string, 0, len(wanted))
	for key := range wanted {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i][0] != keys[j][0] {
			return keys[i][0] < keys[j][0]
		}
		return keys[i][1] < keys[j][1]
	})
	table := Table{Cutoff: cutoff.UTC().Format(time.RFC3339), Providers: map[string]map[string]Entry{}}
	for _, key := range keys {
		address, version := key[0], key[1]
		if !addrFormat.MatchString(address) || !verFormat.MatchString(version) {
			return fmt.Errorf("lock entry %q %q is not a registry address and X.Y.Z version", address, version)
		}
		url := SHA256SumsURL(address, version)
		published, err := publishedAt(address, version, fetch)
		if err != nil {
			return err
		}
		sums, err := officialSums(url, fetch)
		if err != nil {
			return err
		}
		if table.Providers[address] == nil {
			table.Providers[address] = map[string]Entry{}
		}
		table.Providers[address][version] = Entry{PublishedAt: published, SHA256SumsURL: url, SHA256Sums: sums}
	}
	out, err := json.MarshalIndent(table, "", "  ")
	if err != nil {
		return err
	}
	// Write beside the table and rename, so a crash cannot leave a half-written table behind.
	staging, err := os.CreateTemp(filepath.Dir(tablePath), filepath.Base(tablePath)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(staging.Name())
	if _, err := staging.Write(append(out, '\n')); err != nil {
		staging.Close()
		return err
	}
	if err := staging.Close(); err != nil {
		return err
	}
	if err := os.Chmod(staging.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(staging.Name(), tablePath)
}
