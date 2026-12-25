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
	for _, arguments := range [][]string{{"vet", "./..."}, {"test", "./..."}} {
		command := exec.Command("go", arguments...)
		command.Stdout, command.Stderr = os.Stdout, os.Stderr
		if err := command.Run(); err != nil {
			log.Fatalf("go %s failed: %v", arguments[0], err)
		}
	}
}
