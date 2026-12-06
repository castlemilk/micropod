package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/castlemilk/micropod/dockercli/internal/credentials"
	"github.com/castlemilk/micropod/dockercli/internal/engine"
	"github.com/castlemilk/micropod/dockercli/internal/format"
	"github.com/castlemilk/micropod/dockercli/internal/opts"
)

// `docker search`: the engine searches when it can (GET /images/search).
// A Micropod engine does not search registries (it answers 501), so this
// command then asks the registry's search API itself, as dockerd does: the
// registry's v1 search (Docker Hub's https://index.docker.io/v1/search),
// with dockerd's filters (is-official, stars, the deprecated is-automated)
// and limit (1 to 100, 25 by default), its errors in dockerd's words.

const defaultSearchTable = "table {{.Name}}\t{{.Description}}\t{{.StarCount}}\t{{.IsOfficial}}"

var searchHeader = map[string]string{
	"Name": "NAME", "Description": "DESCRIPTION", "StarCount": "STARS", "IsOfficial": "OFFICIAL",
}

// searchResult is one result, as the engine and the registry answer.
type searchResult struct {
	StarCount   int    `json:"star_count"`
	IsOfficial  bool   `json:"is_official"`
	Name        string `json:"name"`
	IsAutomated bool   `json:"is_automated"`
	Description string `json:"description"`
}

type searchRow struct {
	trunc, json bool
	s           searchResult
}

func (r *searchRow) MarshalJSON() ([]byte, error) {
	r.json = true
	return format.MethodsJSON(r)
}
func (r *searchRow) Name() string { return r.s.Name }
func (r *searchRow) Description() string {
	d := strings.NewReplacer("\n", " ", "\r", " ").Replace(r.s.Description)
	if r.trunc {
		d = ellipsis(d, 45)
	}
	return d
}
func (r *searchRow) StarCount() string { return strconv.Itoa(r.s.StarCount) }
func (r *searchRow) IsOfficial() string {
	switch {
	case r.s.IsOfficial && r.json:
		return "true"
	case r.s.IsOfficial:
		return "[OK]"
	case r.json:
		return "false"
	}
	return ""
}

// splitSearchTerm is the index a search term names ("docker.io" for none)
// and the term to send it.
func splitSearchTerm(term string) (index, remote string) {
	parts := strings.SplitN(term, "/", 2)
	if len(parts) == 1 || (!strings.Contains(parts[0], ".") && !strings.Contains(parts[0], ":") && parts[0] != "localhost") {
		return "docker.io", term
	}
	return parts[0], parts[1]
}

func (c *CLI) searchCommand() *cobra.Command {
	var noTrunc bool
	var limit int
	var f string
	filters := opts.NewFilterValue()
	cmd := &cobra.Command{
		Use:   "search [OPTIONS] TERM",
		Short: "Search Docker Hub for images",
		Args:  exactly(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			term := args[0]
			flt, _ := filters.Parsed()
			if _, ok := flt["is-automated"]; ok {
				fmt.Fprintln(c.streams.Err, `WARNING: the "is-automated" filter is deprecated, and searching for "is-automated=true" will not yield any results in future.`)
			}
			index, _ := splitSearchTerm(term)
			client, ctx, err := c.api(cmd)
			if err != nil {
				return err
			}
			q := url.Values{"term": {term}}
			if limit > 0 {
				q.Set("limit", strconv.Itoa(limit))
			}
			if enc := flt.Encode(); enc != "" {
				q.Set("filters", enc)
			}
			var results []searchResult
			resp, hint, err := c.registryRequest(ctx, client, index, http.MethodGet, "/images/search", q, nil, nil)
			var api *engine.APIError
			switch {
			case errors.As(err, &api) && (api.Status == http.StatusNotImplemented || api.Status == http.StatusNotFound):
				// An engine that does not search: as dockerd would. A
				// stored login goes only to Micropod's engine, so the
				// registry gets the user's own (DOCKER_AUTH_CONFIG,
				// config.json) or none.
				direct, ok := c.dockerLogin(index, true)
				if !ok {
					direct, _ = c.dockerLogin(index, false)
				}
				results, err = searchRegistry(ctx, term, limit, flt, direct)
				if err != nil {
					return withAuthHint(err, hint)
				}
			case err != nil:
				return withAuthHint(err, hint)
			default:
				err = json.NewDecoder(resp.Body).Decode(&results)
				resp.Body.Close()
				if err != nil {
					return err
				}
			}
			tmpl := listFormat(f, false, defaultSearchTable, "")
			rows := make([]any, 0, len(results))
			for _, r := range results {
				rows = append(rows, &searchRow{trunc: !noTrunc, s: r})
			}
			return format.WriteHeader(c.streams.Out, "", tmpl, searchHeader, rows)
		},
		DisableFlagsInUseLine: true,
	}
	fl := cmd.Flags()
	fl.BoolVar(&noTrunc, "no-trunc", false, "Don't truncate output")
	fl.VarP(filters, "filter", "f", "Filter output based on conditions provided")
	fl.IntVar(&limit, "limit", 0, "Max number of search results")
	fl.StringVar(&f, "format", "", "Pretty-print search using a Go template")
	return cmd
}

// searchIndexURL is a registry's v1 API for an index name; Docker Hub's
// for docker.io (a variable for tests).
var searchIndexURL = func(index string) string {
	if index == "docker.io" {
		return "https://index.docker.io/v1/"
	}
	return "https://" + index + "/v1/"
}

// searchClient asks a registry's search API: HTTPS only, including every
// redirect, and a login (Authorization) never follows a redirect to another
// host, a subdomain included (a variable for tests).
var searchClient = &http.Client{
	Timeout: 30 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if req.URL.Scheme != "https" {
			return fmt.Errorf("refusing a redirect to %s: not HTTPS", req.URL.Redacted())
		}
		if !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
			req.Header.Del("Authorization")
		}
		return nil
	},
}

// daemonError is an error as dockerd would answer it.
func daemonError(status int, format string, args ...any) error {
	return &engine.APIError{Status: status, Message: fmt.Sprintf(format, args...)}
}

// searchRegistry is dockerd's search (daemon/pkg/registry Service.Search):
// filters checked, the registry's v1 search asked, results filtered.
func searchRegistry(ctx context.Context, term string, limit int, flt opts.Filters,
	auth credentials.AuthConfig) ([]searchResult, error) {
	for key := range flt {
		if key != "is-automated" && key != "is-official" && key != "stars" {
			return nil, daemonError(http.StatusBadRequest, "invalid filter '%s'", key)
		}
	}
	boolFilter := func(key string) (bool, error) {
		values, ok := flt[key]
		if !ok {
			return false, nil
		}
		isFalse, isTrue := values["0"] || values["false"], values["1"] || values["true"]
		if isFalse == isTrue {
			return false, daemonError(http.StatusBadRequest, "invalid filter '%s=%v'", key, flt.Values(key))
		}
		return isTrue, nil
	}
	automated, err := boolFilter("is-automated")
	if err != nil {
		return nil, err
	}
	if automated {
		return []searchResult{}, nil
	}
	official, err := boolFilter("is-official")
	if err != nil {
		return nil, err
	}
	stars := 0
	for _, v := range flt.Values("stars") {
		n, err := strconv.Atoi(v)
		if err != nil {
			return nil, daemonError(http.StatusBadRequest, "invalid filter 'stars=%s': %v", v, err)
		}
		stars = max(stars, n)
	}
	if strings.Contains(term, "://") {
		return nil, daemonError(http.StatusBadRequest,
			"invalid repository name: repository name (%s) should not have a scheme", term)
	}
	index, remote := splitSearchTerm(term)
	if index == "docker.io" {
		remote = strings.TrimPrefix(remote, "library/")
	}
	if limit == 0 {
		limit = 25
	}
	if limit < 1 || limit > 100 {
		return nil, daemonError(http.StatusBadRequest, "limit %d is outside the range of [1, 100]", limit)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	u := searchIndexURL(index) + "search?q=" + url.QueryEscape(remote) + "&n=" + url.QueryEscape(strconv.Itoa(limit))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return nil, daemonError(http.StatusBadRequest, "error building request: %v", err)
	}
	req.Header.Set("X-Docker-Token", "true")
	if auth.Username != "" && auth.Password != "" {
		req.SetBasicAuth(auth.Username, auth.Password)
	}
	res, err := searchClient.Do(req)
	if err != nil {
		return nil, daemonError(http.StatusInternalServerError, "%v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, daemonError(http.StatusInternalServerError, "unexpected status code %d", res.StatusCode)
	}
	var body struct {
		Results []searchResult `json:"results"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
		return nil, daemonError(http.StatusInternalServerError, "error decoding search results: %v", err)
	}
	out := []searchResult{}
	for _, r := range body.Results {
		if _, ok := flt["is-official"]; ok && official != r.IsOfficial {
			continue
		}
		if _, ok := flt["stars"]; ok && r.StarCount < stars {
			continue
		}
		r.IsAutomated = false
		out = append(out, r)
	}
	return out, nil
}
