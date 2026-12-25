// build-stage builds the stages that a stages file describes, and runs each stage's commands under confined.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"verity-disk-builder/registry"
)

// resultFile is the name of the file in a built stage's directory that holds its result.
const resultFile = "result.json"

// rootRelative returns the form of an absolute path that os.Root takes.
func rootRelative(name string) string { return path.Clean("./" + strings.TrimPrefix(name, "/")) }

// A result is what a later stage inherits from a built one.
type result struct {
	Environment      map[string]string
	WorkingDirectory string
}

type builder struct {
	stages                  stagesFile
	stagesDirectory         string
	arguments               map[string]string
	context, work, confined string
	stepCgroup              string
}

func rootfsDirectory(directory string) string { return filepath.Join(directory, "rootfs") }

// build returns the directory of the stage or base image, which it builds when the work directory lacks it.
func (b builder) build(name string) (string, result, error) {
	built := result{Environment: map[string]string{"HOME": "/root"}, WorkingDirectory: "/"}
	index := slices.IndexFunc(b.stages.Stages, func(s stage) bool { return s.Name == name })
	// The replaced characters separate a path's parts and a reference's tag.
	separators := strings.NewReplacer("/", "_", ":", "_")
	key := separators.Replace(name)
	if index >= 0 {
		given := b.givenArguments(b.stages.Stages[index])
		for _, argument := range slices.Sorted(maps.Keys(given)) {
			key += "-" + argument + "=" + separators.Replace(given[argument])
		}
	}
	directory := filepath.Join(b.work, key)
	record, err := os.ReadFile(filepath.Join(directory, resultFile))
	if err == nil {
		return directory, built, json.Unmarshal(record, &built)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", built, err
	}
	// A stage's name in the work directory belongs to a complete stage alone.
	partial := directory + ".partial"
	if err := os.RemoveAll(partial); err != nil {
		return "", built, err
	}
	if err := os.Mkdir(partial, 0o700); err != nil {
		return "", built, err
	}
	if index < 0 {
		keyFile, ok := b.stages.BaseImageKeys[name]
		if !ok {
			return "", built, fmt.Errorf("The name %s must be a stage, or a base image that has a key.", name)
		}
		publicKey, err := os.ReadFile(filepath.Join(b.stagesDirectory, keyFile))
		if err != nil {
			return "", built, err
		}
		environment, err := registry.Pull(name, publicKey, rootfsDirectory(partial))
		if err != nil {
			return "", built, err
		}
		for _, assignment := range environment {
			variable, value, _ := strings.Cut(assignment, "=")
			built.Environment[variable] = value
		}
	} else if err := b.runStage(b.stages.Stages[index], rootfsDirectory(partial), &built); err != nil {
		return "", built, fmt.Errorf("The stage %s failed: %w", name, err)
	}
	record, err = json.Marshal(built)
	if err != nil {
		return "", built, err
	}
	if err := os.WriteFile(filepath.Join(partial, resultFile), record, 0o600); err != nil {
		return "", built, err
	}
	return directory, built, os.Rename(partial, directory)
}

func (b builder) givenArguments(current stage) map[string]string {
	given := map[string]string{}
	for _, argument := range current.Arguments {
		if value, ok := b.arguments[argument]; ok {
			given[argument] = value
		}
	}
	return given
}

// runStage makes the stage's rootfs from its parent and performs its steps, updating what later stages inherit.
func (b builder) runStage(current stage, rootfs string, built *result) error {
	var missing []string
	expand := func(text string) string {
		return os.Expand(text, func(name string) string {
			value, ok := b.arguments[name]
			if !ok {
				missing = append(missing, name)
			}
			return value
		})
	}
	copyTree := func(sourceDirectory string, sources []string, target string, owner *ownerIDs) error {
		source, err := os.OpenRoot(sourceDirectory)
		if err != nil {
			return err
		}
		defer source.Close()
		root, err := os.OpenRoot(rootfs)
		if err != nil {
			return err
		}
		defer root.Close()
		for _, name := range sources {
			from := rootRelative(expand(name))
			to := rootRelative(target)
			info, err := source.Lstat(from)
			if err != nil {
				return err
			}
			// A file goes into a target that names a directory.
			if existing, err := root.Stat(to); !info.IsDir() && (strings.HasSuffix(target, "/") || (err == nil && existing.IsDir())) {
				to = path.Join(to, path.Base(from))
			}
			if err := root.MkdirAll(path.Dir(to), 0o755); err != nil {
				return err
			}
			if err := (copier{source, root, owner, map[uint64]string{}}).copy(from, to); err != nil {
				return err
			}
		}
		return nil
	}
	if err := os.Mkdir(rootfs, 0o755); err != nil {
		return err
	}
	if current.From != nil {
		directory, parent, err := b.build(expand(*current.From))
		if err != nil {
			return err
		}
		maps.Copy(built.Environment, parent.Environment)
		built.WorkingDirectory = parent.WorkingDirectory
		if err := copyTree(rootfsDirectory(directory), []string{"."}, "/", nil); err != nil {
			return err
		}
	}
	for _, step := range current.Steps {
		maps.Copy(built.Environment, step.Environment)
		if step.WorkingDirectory != nil {
			built.WorkingDirectory = *step.WorkingDirectory
			root, err := os.OpenRoot(rootfs)
			if err != nil {
				return err
			}
			err = root.MkdirAll(rootRelative(*step.WorkingDirectory), 0o755)
			root.Close()
			if err != nil {
				return err
			}
		}
		if fileCopy := step.Copy; fileCopy != nil {
			sourceDirectory, owner := b.context, fileCopy.Owner
			if fileCopy.From != nil {
				directory, _, err := b.build(*fileCopy.From)
				if err != nil {
					return err
				}
				sourceDirectory = rootfsDirectory(directory)
			} else if owner == nil {
				owner = &ownerIDs{}
			}
			if err := copyTree(sourceDirectory, fileCopy.Sources, expand(fileCopy.Target), owner); err != nil {
				return err
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("The stage needs the arguments %s.", strings.Join(missing, ", "))
		}
		if len(step.Run) > 0 {
			if err := b.runCommand(current, step, rootfs, *built); err != nil {
				return fmt.Errorf("The command %s failed: %w", strings.Join(step.Run, " "), err)
			}
		}
	}
	return nil
}

func (b builder) runCommand(current stage, step step, rootfs string, built result) error {
	environment := maps.Clone(built.Environment)
	maps.Copy(environment, b.givenArguments(current))
	root, err := os.OpenRoot(rootfs)
	if err != nil {
		return err
	}
	defer root.Close()
	// confined looks a name up in two directories alone, so the program is found on the stage's PATH here.
	command := slices.Clone(step.Run)
	if !strings.Contains(command[0], "/") {
		for _, directory := range filepath.SplitList(environment["PATH"]) {
			candidate := path.Join(directory, step.Run[0])
			if _, err := root.Lstat(rootRelative(candidate)); err == nil {
				command[0] = candidate
				break
			}
		}
	}
	var binds []bind
	service := map[string]any{"name": "step", "command": command, "wait": true, "unlimited_log": true}
	if !step.PrivateNetwork {
		binds = append(binds, bind{Source: "/etc/resolv.conf", Target: "/etc/resolv.conf"})
	} else {
		service["private_network_namespace"] = struct{}{}
	}
	for _, bound := range step.Binds {
		if bound.From == nil {
			return fmt.Errorf("The bind of %s lacks the stage that holds it.", bound.Source)
		}
		directory, _, err := b.build(*bound.From)
		if err != nil {
			return err
		}
		binds = append(binds, bind{Source: filepath.Join(rootfsDirectory(directory), bound.Source), Target: bound.Target})
	}
	service["environment"] = func() (variables []string) {
		for _, name := range slices.Sorted(maps.Keys(environment)) {
			variables = append(variables, name+"="+environment[name])
		}
		return variables
	}()
	if current.UserAndGroupNumber == nil {
		service["capabilities"] = []string{"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_FOWNER", "CAP_FSETID", "CAP_KILL", "CAP_NET_BIND_SERVICE",
			"CAP_SETFCAP", "CAP_SETGID", "CAP_SETPCAP", "CAP_SETUID", "CAP_SYS_CHROOT"}
	} else {
		service["user_number"], service["group_number"] = *current.UserAndGroupNumber, *current.UserAndGroupNumber
	}
	service["image_root"] = map[string]any{"directory": rootfs, "working_directory": built.WorkingDirectory, "binds": binds}
	configuration, err := json.Marshal(map[string]any{"services": []any{service}})
	if err != nil {
		return err
	}
	configurationFile := filepath.Join(b.work, "step.json")
	if err := os.WriteFile(configurationFile, configuration, 0o600); err != nil {
		return err
	}
	// The stage keeps only its own files, so the mount points that confined adds are removed.
	added := []string{"proc", "sys", "dev"}
	for _, bound := range binds {
		added = append(added, rootRelative(bound.Target))
	}
	added = slices.DeleteFunc(added, func(name string) bool {
		_, err := root.Lstat(name)
		return err == nil
	})
	if err := os.Mkdir(b.stepCgroup, 0o755); err != nil {
		return err
	}
	cgroup, err := os.Open(b.stepCgroup)
	if err != nil {
		return err
	}
	defer cgroup.Close()
	started := time.Now()
	log.Printf("The stage %s runs %s.", current.Name, strings.Join(step.Run, " "))
	run := exec.Command(b.confined, "run", configurationFile, b.stepCgroup)
	run.Stdout, run.Stderr = os.Stdout, os.Stderr
	run.SysProcAttr = &syscall.SysProcAttr{UseCgroupFD: true, CgroupFD: int(cgroup.Fd())}
	failure := run.Run()
	log.Printf("The command ran for %s.", time.Since(started).Round(time.Second))
	// confined leaves empty cgroups below the step's, and the kernel removes a cgroup from its leaves up.
	entries, err := os.ReadDir(b.stepCgroup)
	for _, entry := range entries {
		if entry.IsDir() {
			err = errors.Join(err, os.Remove(filepath.Join(b.stepCgroup, entry.Name())))
		}
	}
	err = errors.Join(failure, err, os.Remove(b.stepCgroup))
	for _, name := range added {
		if removal := root.Remove(name); removal != nil && !errors.Is(removal, fs.ErrNotExist) {
			err = errors.Join(err, removal)
		}
	}
	return err
}

func main() {
	log.SetFlags(0)
	stagesPath := flag.String("stages", "stages.json", "Name the stages file.")
	context := flag.String("context", ".", "Name the directory that context copies read.")
	work := flag.String("work", "", "Name the directory that holds the built stages.")
	confined := flag.String("confined", "/usr/local/bin/confined-init", "Name the confined init program.")
	flag.Parse()
	if *work == "" || flag.NArg() == 0 {
		log.Fatal("Run the program as: build-stage -work DIRECTORY [flags] STAGE... [NAME=value...]")
	}
	parsed, err := readStagesFile(*stagesPath)
	if err != nil {
		log.Fatal(err)
	}
	arguments := maps.Clone(parsed.Arguments)
	var targets []string
	for _, operand := range flag.Args() {
		if name, value, ok := strings.Cut(operand, "="); ok {
			arguments[name] = value
		} else {
			targets = append(targets, operand)
		}
	}
	// A cgroup with children holds processes only in those children, so the program moves into one beside the steps'.
	membership, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		log.Fatal(err)
	}
	delegated := "/sys/fs/cgroup" + strings.TrimSpace(strings.TrimPrefix(string(membership), "0::"))
	if err := os.Mkdir(delegated+"/build-stage", 0o755); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(delegated+"/build-stage/cgroup.procs", []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(delegated+"/cgroup.subtree_control", []byte("+memory +pids +cpu"), 0o644); err != nil {
		log.Fatal(err)
	}
	directory, err := filepath.Abs(*work)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		log.Fatal(err)
	}
	b := builder{stages: parsed, stagesDirectory: filepath.Dir(*stagesPath), arguments: arguments, context: *context, work: directory,
		confined: *confined, stepCgroup: delegated + "/step"}
	for _, target := range targets {
		if _, _, err := b.build(target); err != nil {
			log.Fatal(err)
		}
	}
}
