# Stages

`build-stage/stages.go` defines each stage of sealed-Go-Linux's image. A stage's function starts from another stage, copies files, sets variables, and runs commands in order. A command can see another stage's path read-only, and the last command of `rootfs` has only a loopback interface.

The copies of the `rootfs` stage are the list of everything the VM holds.

`build-stage` takes the stages to build, and arguments as `NAME=value`: `jobs`, `project`, `caddy_tag`, `llvm_version`, `kernel_version`, `refpolicy_version`, and `selinux_version`. A stage's arguments reach its commands in their environment.

Each command runs under `confined init run`. A command of user 0 holds the capabilities that Podman grants by default, under confined's default system call filter. The program needs a cgroup of its own, such as `systemd-run -p Delegate=yes` gives it.

The work directory holds each built stage, and the program reuses a stage that it holds, so each new build takes a new work directory.

The context directory is a sealed-Go-Linux checkout. Some stages also copy files that sealed-Go-Linux's `build-image` puts there, such as `project-sources/`, `website/`, and the outputs of earlier stages in `project-binaries/`, `caddy-binary/`, `kernel-modules/`, and `site/`.
