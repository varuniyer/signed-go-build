# CI for a repository

`ci/infrastructure.yaml` is a CloudFormation stack for one CodeCommit repository. A push to its `main` branch, a push to the `main` branch of the repository of a Go module that it imports from `../MODULE`, or the daily schedule starts a build instance and a test instance, which run `signed-go-build ci`.

Each instance stops early while the signed build is up to date, which means it holds the head commit, the newest Go, and the current `signed-go-build`. Otherwise the test instance builds the repository's `./check`, runs the program, and records a result in the stack's bucket. The test role's one KMS permission is `kms:GetPublicKey`, on the stack's key and on each module's.

The build instance compiles the program at the repository's root and the programs of its `init/` module into one `REPOSITORY-linux-arm64.tar.gz`. After a passed result, it publishes the archive as a signed build under the stack's own KMS key (see [Signed builds](signed-builds.md)). It then creates a GitHub release with the archive and its `SHA256SUMS` (see [GitHub releases](github-releases.md)). Each job's last log is at `logs/` in the bucket.

For a repository that holds library packages alone, the build instance publishes `REPOSITORY-source.tar.gz` instead, which holds the files of the head commit under the repository's name.

Each result is an empty object at `test-results/RUN/GO-COMMIT-passed` or `-failed`, which names the state machine's run. The launch templates give the jobs their flags, and `signed-go-build ci` with a missing flag prints them.

Each instance installs `git` with `dnf`. [`ci/install-go`](../ci/install-go) then unpacks go.dev's newest release under Google's signature, and the Fedora image holds the AWS CLI and `gpg`.

## Deploy a repository's CI

You need the CodeCommit repositories `signed-go-build` and the one to build, each with a `main` branch. You need the same commit on GitHub too, because the release tags it there.

1. Store a GitHub token that may write the releases, from a file, so the token stays off the command line. Without it, a run publishes the signed build alone.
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
