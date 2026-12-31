package main

import (
	"log"
	"os"
	"os/exec"
)

func main() {
	log.SetFlags(0)
	unformatted, err := exec.Command("gofmt", "-l", ".").Output()
	if err != nil {
		log.Fatalf("gofmt failed: %v", err)
	}
	if len(unformatted) > 0 {
		log.Fatalf("gofmt would change:\n%s", unformatted)
	}
	// The operator's commands in ci are a module of their own, which ./... of the root leaves out.
	for _, module := range []string{".", "ci"} {
		for _, arguments := range [][]string{{"vet", "./..."}, {"test", "./..."}} {
			command := exec.Command("go", arguments...)
			command.Dir, command.Stdout, command.Stderr = module, os.Stdout, os.Stderr
			if err := command.Run(); err != nil {
				log.Fatalf("go %s failed in %s: %v", arguments[0], module, err)
			}
		}
	}
}
