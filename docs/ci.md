# CI for a repository

`ci/infrastructure.yaml` is a CloudFormation stack for one CodeCommit repository. A push to its `main` branch, a push to the `main` branch of the repository of one of its library modules, or the daily schedule starts a build instance and a test instance, which run `signed-go-build ci`.

Each instance stops early while the signed build is up to date, which means it holds the head commit, the newest Go, and the current `signed-go-build`. Otherwise the test instance clones `main` of the Go-CI-checks package beside the repository, where the check command imports it from, builds the repository's `./check`, runs the program, and records a result in the stack's bucket. The test role's one KMS permission is `kms:GetPublicKey`, on the stack's key and on each module's. The build role alone signs the GitHub App's requests.

The build instance compiles the program at the repository's root and the programs of its `init/` module into one `REPOSITORY-linux-arm64.tar.gz`. After a passed result, it publishes the archive as a signed build under the stack's own KMS key (see [Signed builds](signed-builds.md)). It then creates a GitHub release with the archive and its `SHA256SUMS` (see [GitHub releases](github-releases.md)). Each job's last log is at `logs/` in the bucket.

While the GitHub App is installed on the repository, the build instance records its result as the status `CI` of the commit at GitHub, which shows it beside the commit. The state is `success` once the build and the release are published, `failure` when the check failed, and `error` when the job stopped for another reason. A job that stops before it finds that the signed build is out of date, or on an instance that ends first, records nothing.

For a repository that holds library packages alone, the build instance publishes `REPOSITORY-source.tar.gz` instead, which holds the files of the head commit under the repository's name.

A repository whose go.mod replaces such a library module with `../MODULE`, or requires it at a commit of its GitHub repository, names the module's CodeCommit repository in its stack's `ModuleRepositories`, a list. Each stack records its bucket and its key's alias in Parameter Store, as `/signed-go-build/REPOSITORY/bucket` and `/signed-go-build/REPOSITORY/key`, where both instances read them for each module.

Both instances then wait until the module's signed build is that of the head of the module's `main` under the newest Go and the current `signed-go-build`. They verify it under the key of the module's stack and unpack it beside the clone, where each member must be a file or a directory under the module's name. In the clone's go.mod they then replace each module that it requires and leaves unreplaced with the directory of the module's name beside the clone, Go-CI-checks on the test instance included.

Each module's commit is a version of the repository's build. The roles read objects under a module's name in every bucket of the account, and the signature under the module's key is what admits a build.

Each result is an empty object at `test-results/RUN/GO-COMMIT-passed` or `-failed`, which names the state machine's run. Each `-module` adds its commit after COMMIT, so the build instance waits for a result of the same commits. The launch templates give the jobs their flags, and `signed-go-build ci` with a missing flag prints them.

Each instance installs `git` with `dnf`. [`ci/install-go`](../ci/install-go) then unpacks go.dev's newest release under Google's signature, and the Fedora image holds the AWS CLI and `gpg`.

## Deploy a repository's CI

You need the CodeCommit repositories `signed-go-build` and the one to build, each with a `main` branch. You need the same commit on GitHub too, because the release tags it there.

You also need the AWS CLI with a sign-in that can create IAM roles, because both commands below take its credentials. They work in the region of its configuration. `deploy-stacks` takes the credentials again after each pause between two checks of a stack's status, so it can run longer than one session token lasts.

The commands read their configuration with [TOML-to-JSON](https://github.com/varuniyer/TOML-to-JSON), whose checkout stands beside this repository's.

`ci/stacks.toml` names the repositories that have a CI stack. Its `github_repositories` gives each CodeCommit repository's GitHub repository as OWNER/REPO, and its `fedora_release` the Fedora Cloud release of the instances' AMI. Edit it for your repositories.

1. Set up the [GitHub App](https://docs.github.com/en/apps/creating-github-apps/about-creating-github-apps/about-creating-github-apps) that publishes the releases and records the statuses:
   ```
   go -C ci run . set-github-app
   ```
   The command prints the address at which you create the App and the steps to take on the App's page. The App is private and has write access to Contents and Commit statuses. The command makes the address from the owner of the GitHub repositories in `stacks.toml`. That owner must be your personal account. The command then asks for the App's client ID and the path of the private key that your browser downloaded. It imports the key into KMS as `alias/signed-go-build-github-app`, where it signs and stays unreadable, and records the client ID in Parameter Store as `/signed-go-build/github-app/client-id`. Last, it asks GitHub for a token for each repository of `stacks.toml`, and names each one that the installation leaves out. Delete the downloaded file afterward.

   To add a repository later, add it to the App's installation. A rerun with the same key and client ID writes nothing. A run with a new key moves the alias to it and schedules the earlier key's deletion, after which you delete the earlier key on the App's page.
2. Deploy the stacks:
   ```
   go -C ci run . deploy-stacks
   ```
   The command creates the stack `signed-go-build-REPOSITORY` of each repository, or updates it when its template or one of these parameters differs. It names the region's default VPC and the newest arm64 AMI of the Fedora Cloud release. Its library modules are the `../MODULE` directories that the go.mod at the head of the repository's `main` replaces, and the GitHub repositories of `stacks.toml` that it requires. Go-CI-checks and signed-go-build stay out of them. It also passes each stack its `DailySchedule`, the start time of the stack's daily run. Every other parameter takes the template's default at each create and update. A repository's instances wait for the first signed build of each of its modules. The command therefore deploys a module's stack before the stacks of the repositories that replace it. It stops when `stacks.toml` leaves a module out.

   The stacks' daily runs start 20 minutes apart in the same order, the first at 16:00 CST (17:00 CDT). The two instances of a run take 10 vCPUs, so three runs fit in an EC2 quota of 32 vCPUs, and the spacing keeps to that while each run ends within an hour. A run whose launch exceeds the quota fails, and the next push or daily run starts a new one.
