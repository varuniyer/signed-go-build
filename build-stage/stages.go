package main

import (
	"encoding/json"
	"fmt"
	"os"
)

type stagesFile struct {
	BaseImages map[string]baseImage `json:"base_images"`
	Arguments  map[string]string    `json:"arguments"`
	Stages     []stage              `json:"stages"`
}

// A baseImage names a container image and the PEM public key that signs it. The key's path is relative
// to the stages file's directory.
type baseImage struct {
	Image string `json:"image"`
	Key   string `json:"key"`
}

// A stage without From starts empty.
// A stage without a user and group number runs its commands as user 0.
type stage struct {
	Name               string   `json:"name"`
	From               *string  `json:"from"`
	Arguments          []string `json:"arguments"`
	UserAndGroupNumber *int     `json:"user_and_group_number"`
	Steps              []step   `json:"steps"`
}

// A step's binds and its private network belong to its run.
type step struct {
	Environment      map[string]string `json:"environment"`
	WorkingDirectory *string           `json:"working_directory"`
	Copy             *fileCopy         `json:"copy"`
	Run              []string          `json:"run"`
	Binds            []bind            `json:"binds"`
	PrivateNetwork   bool              `json:"private_network"`
}

// A fileCopy without a stage in From takes its sources from the context directory.
type fileCopy struct {
	From    *string   `json:"from"`
	Sources []string  `json:"sources"`
	Target  string    `json:"target"`
	Owner   *ownerIDs `json:"owner"`
}

// A bind of the stages file names a stage in From, and a bind of a confined configuration omits From.
type bind struct {
	From   *string `json:"from,omitempty"`
	Source string  `json:"source"`
	Target string  `json:"target"`
}

func readStagesFile(name string) (stagesFile, error) {
	var parsed stagesFile
	file, err := os.Open(name)
	if err != nil {
		return parsed, err
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&parsed); err != nil {
		return parsed, fmt.Errorf("The stages file %s failed to parse: %w", name, err)
	}
	return parsed, nil
}
