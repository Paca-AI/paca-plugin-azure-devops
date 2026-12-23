package main

import (
	"context"
	"net/url"
	"strings"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

// validBranchName applies git's core rules for a branch name.
func validBranchName(name string) bool {
	if name == "" || len(name) > 250 || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") ||
		strings.HasPrefix(name, "-") || strings.Contains(name, "..") || strings.Contains(name, "//") ||
		strings.HasSuffix(name, ".lock") || strings.HasSuffix(name, ".") || strings.Contains(name, "@{") {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || strings.ContainsRune(" ~^:?*[\\", r) {
			return false
		}
	}
	return true
}

type adoRef struct {
	Name     string `json:"name"`
	ObjectID string `json:"objectId"`
}

// branch looks a branch up. The refs API filters by prefix, so the exact name
// is picked out here.
func (r repoAPI) branch(name string) (adoRef, error) {
	var out struct {
		Value []adoRef `json:"value"`
	}
	if err := r.get(r.base+"/refs?filter="+url.QueryEscape("heads/"+name)+"&$top=1000", &out); err != nil {
		return adoRef{}, err
	}
	for _, ref := range out.Value {
		if ref.Name == "refs/heads/"+name {
			return ref, nil
		}
	}
	return adoRef{}, gp.Errorf(gp.CodeNotFound, "branch %s not found", name)
}

func (r repoAPI) branchInfo(name, sha string) gp.BranchInfo {
	return gp.BranchInfo{Name: name, SHA: sha, URL: webURL(r.path) + "?version=" + url.QueryEscape("GB"+name)}
}

// GetBranch implements gp.BranchManager.
func (p *provider) GetBranch(_ context.Context, req gp.GetBranchRequest) (gp.BranchInfo, error) {
	if !validBranchName(req.Name) {
		return gp.BranchInfo{}, gp.Errorf(gp.CodeValidation, "invalid branch name")
	}
	r, err := p.repoFor(req.Target)
	if err != nil {
		return gp.BranchInfo{}, err
	}
	b, err := r.branch(req.Name)
	if err != nil {
		return gp.BranchInfo{}, err
	}
	return r.branchInfo(req.Name, b.ObjectID), nil
}

// CreateBranch implements gp.BranchManager.
func (p *provider) CreateBranch(_ context.Context, req gp.CreateBranchRequest) (gp.BranchInfo, error) {
	var none gp.BranchInfo
	from := strings.TrimSpace(req.From)
	if from == "" {
		from = req.Target.Repo.DefaultBranch
	}
	if !validBranchName(req.Name) || (from != "" && !validBranchName(from)) {
		return none, gp.Errorf(gp.CodeValidation, "invalid branch name")
	}
	r, err := p.repoFor(req.Target)
	if err != nil {
		return none, err
	}
	if from == "" {
		g, err := r.info()
		if err != nil {
			return none, err
		}
		if from = stripRef(g.DefaultBranch); from == "" {
			return none, gp.Errorf(gp.CodeValidation, "the source branch is required: the repository is empty")
		}
	}
	src, err := r.branch(from)
	if err != nil {
		return none, err
	}
	taken := gp.Errorf(gp.CodeConflict, "branch %s already exists", req.Name)
	if _, err := r.branch(req.Name); err == nil {
		return none, taken
	} else if !isCode(err, gp.CodeNotFound) {
		return none, err
	}
	var out struct {
		Value []struct {
			Success bool   `json:"success"`
			Status  string `json:"updateStatus"`
		} `json:"value"`
	}
	body := []map[string]string{{"name": "refs/heads/" + req.Name, "oldObjectId": zeroSHA, "newObjectId": src.ObjectID}}
	if err := r.call(request{method: "POST", path: r.base + "/refs", body: body}, &out); err != nil {
		return none, err
	}
	// A refused ref update still answers 200.
	if len(out.Value) == 0 || !out.Value[0].Success {
		status := ""
		if len(out.Value) > 0 {
			status = out.Value[0].Status
		}
		switch status {
		case "staleOldObjectId", "refNameConflict":
			return none, taken
		case "writePermissionRequired", "createBranchPermissionRequired", "rejectedByPolicy", "locked":
			return none, gp.Errorf(gp.CodeForbidden, "Azure DevOps refused to create the branch (%s)", status)
		}
		return none, gp.Errorf(gp.CodeValidation, "Azure DevOps could not create the branch (%s)", status)
	}
	return r.branchInfo(req.Name, src.ObjectID), nil
}
