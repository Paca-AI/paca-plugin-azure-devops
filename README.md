# com.paca.azuredevops

Azure DevOps Repos provider for Paca's platform-neutral Git integration (`gitprovider.v1`, see `docs/plugins/git-provider-spi.md` in the Paca repository).

**Azure DevOps Services (dev.azure.com) only.** Azure DevOps Server (on-premises) is not supported.

> [!WARNING]
> This plugin has only been run against a fake Azure DevOps built from Microsoft's documentation. It has **not** been run against a real organization or inside a running Paca. See [Not verified](#not-verified).

| | |
|---|---|
| **Plugin ID** | `com.paca.azuredevops` |
| **Version** | `0.1.0` |
| **Minimum Paca version** | `v0.20.0` |
| **SPI** | `gitprovider.v1` |
| **Repository path** | `organization/project/repository` |

## Setting it up

1. Paca's `PUBLIC_URL` must be **https** and reachable from the internet: Azure DevOps sends Basic-auth service hooks over HTTPS only, and never to localhost or private addresses.
2. Set the plugin's `ENCRYPTION_KEY` config value (64 hex characters).
3. In Azure DevOps, use a dedicated user that is a **Project Administrator** of the projects (needed to create service hooks).
4. Signed in as that user, create a **personal access token for one organization** (global tokens stop working on 27 January 2027) with:

   | Scope | Used for |
   |---|---|
   | Code (Read & write) | repositories, pull requests, git |
   | Code (Status) | the agent run status |
   | Build (Read & execute) | checks, logs, re-runs |
   | Work Items (Read & write) | reading and commenting on work items |
   | Identity (Read) | looking people up |
   | Security (Manage) | reading who may do what (the plugin only reads) |

5. In Paca: a project's **Settings → Git → Connections → Add Azure DevOps**. Enter the organization and the token. Optionally add a read-only token (Code Read) and the token's expiry date.
6. Link repositories under **Settings → Git → Repositories**. Paca creates the service hooks.

A connection covers one organization. Add one per organization.

## How it behaves

| Area | Behaviour |
|---|---|
| Credentials | Static: the stored token. Azure DevOps cannot narrow a token to one repository. |
| Service hooks | Not HMAC-signed. Each subscription sends Basic auth with a generated per-connection secret, which authenticates the sender but not the body. Per repository: push, pull request created, four kinds of pull request update, pull request comment. Per project: build completed (it cannot be filtered by repository). |
| Pull request updates | The payload does not say what changed, so there is one subscription per notification type, each marking itself with an `X-Paca-Notification` header. |
| Mentions | Picking a user in Azure DevOps writes `@<user id>`; that and a typed `@sign-in-name` both count. |
| Comment ids | `<thread>.<comment>`, because comment ids are only unique within a thread. |
| Status | A pull request status (or commit status) named after the run, genre `paca`. |
| Reviews | Emulated: one thread per inline comment, a vote (approve = 10, request changes = *waiting for author*), then a summary thread. |
| Verdicts | 10 and 5 are `approved`, -5 and -10 `changes_requested`, a reset vote `dismissed`. Azure DevOps has no review object, so a listed review is a vote with no body (what the reviewer wrote is in the threads), and commenting without voting is not listed. |
| Reviewed commit | On a vote event, the pull request's head at that moment. In the review list, taken from Azure's "voted" activity entry and the pushes before it; empty when there is none. |
| Diffs | Azure DevOps returns no patch text; the plugin fetches both versions of each file and computes it (at most 100 files, 1 MiB per file). |
| Issues | Azure Boards work items of the repository's project. |
| Permissions | Computed from the Git Repositories security namespace for the user and their groups at repository, project and organization level. If the token cannot read it, the call fails and nothing is assumed. |
| CI config globs | `azure-pipelines*.yml`, `**/azure-pipelines*.yml`, `.azure-pipelines/**`, `.azuredevops/**`. Pipelines may use any YAML path; these do not cover custom ones. |

## Limits

* No **label** or **assignment** triggers, and no **assignees**: Azure DevOps has no hook for a pull request label and no pull request assignees.
* No **reactions**, no **issue list**, and work item comments do not trigger agents (their hooks name no repository).
* Changed files report 0 additions and deletions.
* Code search gives file names only (no line or snippet), and searches what Azure DevOps has indexed.
* Binary files cannot be read through `GetFile`.
* **Who did it** is not always in the payload. A push to a pull request and a review request are attributed to the pull request's author; reopen, publish and edit too. Core's actor policy judges that person.
* A review request is reported once per pull request head commit; removing and re-adding the reviewer without a new push does nothing.
* The voter and reopen/publish/draft changes are recognised from the English summary text of the event.
* Build events are only reported for Azure Repos builds. Pipelines must run on pull requests through a branch policy (build validation) for a build to name its pull request.
* A repository whose project or repository name needs URL encoding (a space, for example) gets an id-based clone URL, to work around a Paca limitation (see below).

## Changes needed in Paca (not made here)

1. **`apps/mcp` credential broker:** it compares the percent-encoded URL path with the decoded path git sends, so a clone URL with `%20` never gets a credential. Decode in `splitRemote`; then this plugin can use name-based clone URLs everywhere.
2. **`apps/web`:** `parseChangeRequestUrl` / `parseBranchUrl` do not understand `…/_git/{repo}/pullrequest/{n}` or `?version=GB{branch}`.
3. **Catalog:** add `com.paca.azuredevops` to `paca-plugins/catalog/plugins.json` with an icon, once there is a release.

## Not verified

Everything against real Azure DevOps. In particular these rest on behaviour that is undocumented, inferred, or from memory of the API:

* `_apis/connectionData` (no reference page) to identify the token's user.
* The payload shapes of the service hooks, resource version `2.0`, the `notificationType` values in subscriptions, and the English wording of `message.text`.
* That the listed token scopes are enough, in particular to create service hooks and to read access control lists.
* The access-control token format `repoV2/{projectId}/{repositoryId}` and the permission calculation.
* Work item comments (`7.1-preview.4`).
* The wording of the vote activity entry (`… voted 10`) that the review list reads the time and commit from.
* Setting `isDraft` on an existing pull request (not in the documented updatable fields).
* Id-based clone URLs (`/{org}/{projectId}/_git/{repositoryId}`).
* The plugin loaded into a Paca instance, and its storage code through the plugin host (the SQL was checked against Postgres 16).

## Development

```bash
cd backend
go vet ./... && go test -race ./...
tinygo build -target=wasip1 -buildmode=c-shared -o backend.wasm .
```

`spi_conformance_test.go` runs the SDK conformance suite against `spi_fakeado_test.go`; `spi_test.go` covers Azure DevOps behaviour.

## License

Apache-2.0, see [LICENSE](LICENSE). The layout and SPI conventions follow [`paca-plugin-gitlab`](https://github.com/Paca-AI/paca-plugin-gitlab).
