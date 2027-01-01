# GitHub releases

`signed-go-build release` creates the next release, `v1`, `v2`, and so on, of a GitHub repository.

```
signed-go-build release -region R -github OWNER/REPO -dependencies dependencies.txt -asset FILE . ../OTHER
```

`dependencies.txt` holds a `dependency DEPENDENCY VERSION` line for each dependency of the released files, a `builder DEPENDENCY VERSION` line for each dependency of their image builder, and a `website DEPENDENCY VERSION` line for each tool of their website. `release` adds the Go version of each attached Go binary. The first clone is the released repository, and the release tags its head.

Each release attaches `contents.txt`, which holds those lines and a `clone CLONE HEAD` line for each clone. The next release compares with it.

The first release's notes are a link to the README. Later notes hold a table under each clone's name, with the hash and first line of each new non-merge commit. They also hold a note on each dependency that changed version, was added, or was removed, under a Dependencies, an Image builder, or a Website tools heading. A changed or added dependency has a link to its release notes when `release` knows where they are. For a clone after the first, the notes link the releases of its project. The project is the GitHub repository that has the same owner and the clone's origin name. The notes list only the commits that are newer than those releases.

## The GitHub App's tokens

`release` and `status` take their access from the GitHub App that [CI](ci.md#deploy-a-repositorys-ci) sets up. Each run has KMS sign a request with the App's private key, in the region of `-region`, and GitHub answers it with a token that ends after an hour. The token grants one permission with write access on one repository: Contents for `release`, and Commit statuses for `status`. The program's AWS credentials (see [Signed builds](signed-builds.md)) need `kms:Sign` on the App's key and `ssm:GetParameters` on its client ID.

A role that holds `kms:Sign` on the key can ask for a token for each repository of the App's installation. Without the App, or for a repository that its installation leaves out, both commands log that and succeed.

## Commit statuses

`signed-go-build status` records a state for a commit, which GitHub shows beside it under the context's name. The state is `error`, `failure`, `pending`, or `success`.

```
signed-go-build status -region R -github OWNER/REPO -commit COMMIT -state success -context CI -description "The check passed."
```

GitHub refuses a status for a commit that the repository lacks, so the commit must be on GitHub first.
