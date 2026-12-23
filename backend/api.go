package main

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

// adoAPI is one authenticated view of an Azure DevOps organization's REST API.
// Every failure comes back as a *gp.Error.
type adoAPI struct {
	org   string
	token string
}

const (
	apiVersion      = "7.1"
	maxErrorMessage = 200

	mainHost   = "https://dev.azure.com"
	vsspsHost  = "https://vssps.dev.azure.com"
	searchHost = "https://almsearch.dev.azure.com"
)

// request is one call. path starts after the organization, e.g.
// "/{project}/_apis/…", and may hold a query.
type request struct {
	method  string
	host    string // mainHost when empty
	path    string
	version string // api-version; apiVersion when empty
	body    any
	accept  string
}

func (a *adoAPI) do(r request) (string, error) {
	if r.host == "" {
		r.host = mainHost
	}
	if r.version == "" {
		r.version = apiVersion
	}
	if r.accept == "" {
		r.accept = "application/json"
	}
	sep := "?"
	if strings.Contains(r.path, "?") {
		sep = "&"
	}
	u := r.host + "/" + a.org + r.path + sep + "api-version=" + r.version
	h := map[string]string{
		"Accept":        r.accept,
		"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(":"+a.token)),
		// Answer 401 instead of redirecting to a sign-in page.
		"X-TFS-FedAuthRedirect": "Suppress",
	}
	payload := ""
	if r.body != nil {
		b, err := json.Marshal(r.body)
		if err != nil {
			return "", gp.Errorf(gp.CodeInternal, "could not encode request")
		}
		payload = string(b)
		h["Content-Type"] = "application/json"
	}
	resp, err := fetch(r.method, u, h, payload)
	if err != nil {
		return "", gp.Errorf(gp.CodeTransient, "Azure DevOps is unreachable")
	}
	// A rejected token may be answered with a sign-in page and status 203 or 302.
	if resp.Status == 203 || resp.Status == 302 {
		return "", gp.Errorf(gp.CodeForbidden, "Azure DevOps rejected the identity's token")
	}
	if resp.Status >= 300 {
		return "", mapError(resp.Status, resp.Body, resp.Headers)
	}
	return resp.Body, nil
}

func (a *adoAPI) call(r request, out any) error {
	text, err := a.do(r)
	if err != nil || out == nil || strings.TrimSpace(text) == "" {
		return err
	}
	if json.Unmarshal([]byte(text), out) != nil {
		return gp.Errorf(gp.CodeInternal, "Azure DevOps returned an unreadable response")
	}
	return nil
}

func (a *adoAPI) get(path string, out any) error {
	return a.call(request{method: "GET", path: path}, out)
}

// mapError classifies a failed REST call onto the SPI's error set.
func mapError(status int, body string, headers map[string]string) error {
	var eb struct {
		Message string `json:"message"`
		TypeKey string `json:"typeKey"`
	}
	_ = json.Unmarshal([]byte(body), &eb)
	msg, cut := cutHead(strings.TrimSpace(eb.Message), maxErrorMessage)
	if cut {
		msg += "…"
	}
	if msg == "" {
		msg = "Azure DevOps answered HTTP " + strconv.Itoa(status)
	}
	switch {
	case status == 429:
		retry := 0
		for k, v := range headers {
			if strings.EqualFold(k, "retry-after") {
				retry, _ = strconv.Atoi(v)
			}
		}
		return gp.RateLimited(retry, "Azure DevOps is rate limiting this identity")
	case status == 401:
		return gp.Errorf(gp.CodeForbidden, "Azure DevOps rejected the identity's token, or the token lacks a scope for this call")
	case status == 403:
		return gp.Errorf(gp.CodeForbidden, "%s", msg)
	case status == 404:
		return gp.Errorf(gp.CodeNotFound, "%s", msg)
	case status == 409 || strings.Contains(eb.TypeKey, "AlreadyExists") || strings.Contains(eb.TypeKey, "PullRequestExists"):
		return gp.Errorf(gp.CodeConflict, "%s", msg)
	case status == 400 || status == 422:
		return gp.Errorf(gp.CodeValidation, "%s", msg)
	case status >= 500:
		return gp.Errorf(gp.CodeTransient, "Azure DevOps is temporarily unavailable")
	}
	return gp.Errorf(gp.CodeInternal, "%s", msg)
}

func isCode(err error, codes ...gp.ErrorCode) bool {
	if err == nil {
		return false
	}
	e := gp.AsError(err)
	for _, c := range codes {
		if e.Code == c {
			return true
		}
	}
	return false
}

func seg(s string) string { return url.PathEscape(s) }

// ── repositories as the API reports them ─────────────────────────────────────

type adoProject struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Visibility string `json:"visibility"`
}

type adoRepo struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Project       adoProject `json:"project"`
	DefaultBranch string     `json:"defaultBranch"`
	IsDisabled    bool       `json:"isDisabled"`
}

func (g adoRepo) path(org string) repoPath { return repoPath{org, g.Project.Name, g.Name} }

type repoProviderRef struct {
	ProjectID string `json:"project_id"`
}

// repoAPI is one identity's view of one repository.
type repoAPI struct {
	*adoAPI
	rec  identityRecord
	path repoPath
	// base is "/{project}/_apis/git/repositories/{repository}".
	base string
}

func (r repoAPI) project() string { return "/" + seg(r.path.Project) }

// info fetches the repository, proving the identity can see it.
func (r repoAPI) info() (adoRepo, error) {
	var g adoRepo
	err := r.get(r.base, &g)
	if err == nil && g.ID == "" {
		err = gp.Errorf(gp.CodeInternal, "Azure DevOps returned an incomplete repository")
	}
	return g, err
}
