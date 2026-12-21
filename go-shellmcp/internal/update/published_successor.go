package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Keep asset-heavy pages small. Allow 20 full pages plus a short
// terminating page, all within the same discovery deadline.
const releasePageSize, releasePageBudget, releasePageBytes = 20, 21, 2 * 1024 * 1024

var releaseRepository = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

type publishedRelease struct {
	Tag         string `json:"tag_name"`
	Name        string `json:"name"`
	PublishedAt string `json:"published_at"`
	Draft       *bool  `json:"draft"`
	Prerelease  *bool  `json:"prerelease"`
}

// publishedSuccessor is the same policy for every OS. A desired build is
// an upper bound, not permission to skip an intervening published release.
// Select the step before touching assets so their availability cannot
// silently move the executor to a release tested against another predecessor.
func publishedSuccessor(builds []int, installed, ceiling int) (int, error) {
	if installed <= 0 || ceiling < 0 {
		return 0, errors.New("installed ShellMCP build identity or requested ceiling is invalid")
	}
	candidate := 0
	for _, build := range builds {
		if build > installed && (ceiling == 0 || build <= ceiling) && (candidate == 0 || build < candidate) {
			candidate = build
		}
	}
	if candidate > 0 && !slices.Contains(builds, installed) {
		return 0, errors.New("installed ShellMCP build is absent from the complete published channel")
	}
	return candidate, nil
}

func parsePublishedBuilds(rows []publishedRelease) ([]int, error) {
	seen := make(map[string]bool, len(rows))
	builds := make([]int, 0, len(rows))
	for _, row := range rows {
		if row.Tag == "" || seen[row.Tag] {
			return nil, errors.New("published ShellMCP index has invalid or duplicate tags")
		}
		seen[row.Tag] = true
		if row.Draft != nil && *row.Draft || row.Prerelease != nil && *row.Prerelease {
			continue
		}
		build, err := ParseTagBuild(row.Tag)
		if err != nil || row.Tag != GitHubDesiredTag(build) {
			continue
		}
		if row.Name != "Bez Hands "+row.Tag && row.Name != "GPTAdmin "+row.Tag {
			continue
		}
		if _, err := time.Parse(time.RFC3339, row.PublishedAt); err != nil || row.Draft == nil || row.Prerelease == nil {
			return nil, errors.New("published ShellMCP release is missing publication metadata")
		}
		builds = append(builds, build)
	}
	if len(builds) == 0 {
		return nil, errors.New("no public ShellMCP full release found")
	}
	return builds, nil
}

// NextGitHubBuild needs a complete, bounded stable release index. A failure
// never becomes a best-effort selection from the latest redirect or a partial
// page. Archive verification and platform replacement remain separate.
func NextGitHubBuild(ctx context.Context, repo string, client *http.Client, installed, ceiling int) (int, error) {
	if installed <= 0 || ceiling < 0 {
		return publishedSuccessor(nil, installed, ceiling)
	}
	if ceiling > 0 && ceiling <= installed {
		return 0, nil
	}
	repo = strings.TrimSpace(repo)
	if repo == "" {
		repo = DefaultGitHubReleaseRepo
	}
	if !releaseRepository.MatchString(repo) || strings.Contains(repo, "..") {
		return 0, errors.New("invalid published ShellMCP release repository")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if client == nil {
		client = &http.Client{}
	}
	var rows []publishedRelease
	for page := 1; page <= releasePageBudget; page++ {
		url := "https://api.github.com/repos/" + repo + "/releases?per_page=" + strconv.Itoa(releasePageSize) + "&page=" + strconv.Itoa(page)
		batch, err := fetchPublishedReleasePage(ctx, client, url)
		if err != nil {
			return 0, err
		}
		rows = append(rows, batch...)
		if len(batch) < releasePageSize {
			builds, err := parsePublishedBuilds(rows)
			if err != nil {
				return 0, err
			}
			return publishedSuccessor(builds, installed, ceiling)
		}
	}
	return 0, errors.New("published ShellMCP release index is incomplete within its page budget")
}

func fetchPublishedReleasePage(ctx context.Context, client *http.Client, endpoint string) ([]publishedRelease, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", UserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("published ShellMCP release index: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("published ShellMCP release index HTTP %d; update deferred", resp.StatusCode)
	}
	if resp.Request == nil || resp.Request.URL == nil || resp.Request.URL.String() != endpoint {
		return nil, errors.New("published ShellMCP release index escaped its requested endpoint")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, releasePageBytes+1))
	if err != nil {
		return nil, fmt.Errorf("published ShellMCP release index read: %w", err)
	}
	var rows []publishedRelease
	if len(raw) > releasePageBytes || json.Unmarshal(raw, &rows) != nil || rows == nil || len(rows) > releasePageSize {
		return nil, errors.New("invalid published ShellMCP release index page")
	}
	return rows, nil
}
