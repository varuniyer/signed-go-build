# Stages

`stages.json` describes each stage of sealed-Go-Linux's Containerfile. `base_images` gives each base image a name, the image as `registry/repository:tag`, and the file of the key that signs it. A stage starts from another stage or a base image that `from` names, or empty without `from`. It performs its steps in order. A step sets variables or the working directory, copies files, or runs a command. A run step can bind a path of another stage read-only, and `"private_network": true` gives the step a network namespace of its own that has only a loopback interface.

`build-stage` takes the stages to build, and arguments as `NAME=value`: `jobs`, `project`, `caddy_tag`, `llvm_version`, `kernel_version`, `refpolicy_version`, and `selinux_version`. A stage's arguments reach its commands in their environment.

Each command runs under `confined init run`. A command of user 0 holds the capabilities that Podman grants by default, under confined's default system call filter. The program needs a cgroup of its own, such as `systemd-run -p Delegate=yes` gives it.

The work directory holds each built stage, and the program reuses a stage that it holds, so each new build takes a new work directory.

The context directory is a sealed-Go-Linux checkout. Some stages also copy files that sealed-Go-Linux's `build-image` puts there, such as `project-sources/`, `website/`, and the outputs of earlier stages in `project-binaries/`, `caddy-binary/`, `kernel-modules/`, and `site/`.
