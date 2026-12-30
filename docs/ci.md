# CI for a repository

`ci/infrastructure.yaml` is a CloudFormation stack for one CodeCommit repository. A push to its `main` branch, a push to the `main` branch of the repository of one of its library modules, or the daily schedule starts a build instance and a test instance, which run `signed-go-build ci`.

Each instance stops early while the signed build is up to date, which means it holds the head commit, the newest Go, and the current `signed-go-build`. Otherwise the test instance clones `main` of the Go-CI-checks package beside the repository, where the check command imports it from, builds the repository's `./check`, runs the program, and records a result in the stack's bucket. The test role's one KMS permission is `kms:GetPublicKey`, on the stack's key and on each module's.

The build instance compiles the program at the repository's root and the programs of its `init/` module into one `REPOSITORY-linux-arm64.tar.gz`. After a passed result, it publishes the archive as a signed build under the stack's own KMS key (see [Signed builds](signed-builds.md)). It then creates a GitHub release with the archive and its `SHA256SUMS` (see [GitHub releases](github-releases.md)). Each job's last log is at `logs/` in the bucket.

A build instance that holds the GitHub token records its result as the status `CI` of the commit at GitHub, which shows it beside the commit. The state is `success` once the build and the release are published, `failure` when the check failed, and `error` when the job stopped for another reason. A job that stops before it reads the token, or on an instance that ends first, records nothing.

For a repository that holds library packages alone, the build instance publishes `REPOSITORY-source.tar.gz` instead, which holds the files of the head commit under the repository's name.

A repository whose go.mod replaces such a library module with `../MODULE` names the module's CodeCommit repository in its stack's `ModuleRepositories`, a list. Each stack records its bucket and its key's alias in Parameter Store, as `/signed-go-build/REPOSITORY/bucket` and `/signed-go-build/REPOSITORY/key`, where both instances read them for each module.

Both instances then wait until the module's signed build is that of the head of the module's `main` under the newest Go and the current `signed-go-build`. They verify it under the key of the module's stack and unpack it beside the clone, where each member must be a file or a directory under the module's name.

Each module's commit is a version of the repository's build. The roles read objects under a module's name in every bucket of the account, and the signature under the module's key is what admits a build.

Each result is an empty object at `test-results/RUN/GO-COMMIT-passed` or `-failed`, which names the state machine's run. Each `-module` adds its commit after COMMIT, so the build instance waits for a result of the same commits. The launch templates give the jobs their flags, and `signed-go-build ci` with a missing flag prints them.

Each instance installs `git` with `dnf`. [`ci/install-go`](../ci/install-go) then unpacks go.dev's newest release under Google's signature, and the Fedora image holds the AWS CLI and `gpg`.

## Deploy a repository's CI

You need the CodeCommit repositories `signed-go-build` and the one to build, each with a `main` branch. You need the same commit on GitHub too, because the release tags it there.

1. Store a GitHub token that may write the releases and the commit statuses, from a file, so the token stays off the command line. A fine-grained token takes the repository permissions Contents and Commit statuses, each with write access. Without the token, a run publishes the signed build alone.
   ```
   aws ssm put-parameter --name /signed-go-build/github-token --type SecureString --value file://token
   ```
2. Deploy the stack with the default VPC and the newest Fedora Cloud arm64 AMI.
   ```
   VPC="$(aws ec2 describe-vpcs --filters Name=is-default,Values=true --query 'Vpcs[0].VpcId' --output text)"
   IMAGE="$(aws ec2 describe-images --owners 125523088429 --filters 'Name=name,Values=Fedora-Cloud-Base-AmazonEC2.aarch64-45-*' --query 'sort_by(Images,&CreationDate)[-1].ImageId' --output text)"
   aws cloudformation deploy --template-file ci/infrastructure.yaml --stack-name signed-go-build-REPOSITORY --capabilities CAPABILITY_IAM \
       --parameter-overrides Repository=REPOSITORY GitHubRepository=OWNER/REPOSITORY "VpcId=$VPC" "ImageId=$IMAGE"
   ```
   For a repository with library modules, add `ModuleRepositories=MODULE,MODULE` to the overrides. Its instances wait for a module's first signed build, so deploy each module's stack too.
