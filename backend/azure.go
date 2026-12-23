package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	plugin "github.com/Paca-AI/plugin-sdk-go"
)

const (
	pluginID    = "com.paca.azuredevops"
	defaultHost = "dev.azure.com"

	// credUsername is the user name git is given next to a token: Azure DevOps
	// reads only the password of a personal access token.
	credUsername = "paca"
	// hookUsername is the Basic-auth user name of the service hooks.
	hookUsername = "paca"
	// notificationHeader tells the parser which kind of pull request update a
	// hook delivers: the payload itself does not say.
	notificationHeader = "X-Paca-Notification"

	setupSessionLife = time.Hour
)

// fetch is the outbound HTTP call; a variable so tests can stub Azure DevOps.
var fetch = plugin.Fetch

func nowStr() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func secretEqual(a, b string) bool {
	return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

var (
	// orgRe is an Azure DevOps organization name.
	orgRe  = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,48}[A-Za-z0-9])?$`)
	guidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	shaRe  = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	// plainNameRe matches a name that needs no percent-encoding in a URL path.
	plainNameRe = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)
)

// nameOK reports whether s can be a project or repository name. Both may hold
// spaces and non-ASCII letters, but none of these characters.
func nameOK(s string) bool {
	return s != "" && s != "." && s != ".." && len(s) <= 256 && s == strings.TrimSpace(s) &&
		!strings.ContainsAny(s, `/\?#%*:<>|"`+"\x00\r\n\t")
}

// repoPath is a repository's "organization/project/repository".
type repoPath struct{ Org, Project, Repo string }

func (r repoPath) String() string { return r.Org + "/" + r.Project + "/" + r.Repo }

func splitFullPath(s string) (repoPath, bool) {
	p := strings.Split(strings.Trim(s, "/"), "/")
	if len(p) != 3 || !orgRe.MatchString(p[0]) || !nameOK(p[1]) || !nameOK(p[2]) {
		return repoPath{}, false
	}
	return repoPath{p[0], p[1], p[2]}, true
}

// webURL is the browser address of a repository.
func webURL(r repoPath) string {
	return "https://" + defaultHost + "/" + r.Org + "/" + url.PathEscape(r.Project) + "/_git/" + url.PathEscape(r.Repo)
}

// cloneURL is the credential-free HTTPS clone address. Core's git tooling
// compares the URL path as written with the decoded path git asks a credential
// for, so a name that needs encoding would never be given one; such a
// repository is addressed by ids instead.
func cloneURL(r repoPath, projectID, repoID string) string {
	if (!plainNameRe.MatchString(r.Project) || !plainNameRe.MatchString(r.Repo)) && projectID != "" && repoID != "" {
		return "https://" + defaultHost + "/" + r.Org + "/" + projectID + "/_git/" + repoID
	}
	return webURL(r)
}

func stripRef(ref string) string { return strings.TrimPrefix(ref, "refs/heads/") }

// cutHead keeps at most n bytes of s without splitting a rune.
func cutHead(s string, n int) (string, bool) {
	if n <= 0 || len(s) <= n {
		return s, false
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}

// cutTail keeps at most the last n bytes of s without splitting a rune.
func cutTail(s string, n int) (string, bool) {
	if n <= 0 || len(s) <= n {
		return s, false
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:], true
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}
