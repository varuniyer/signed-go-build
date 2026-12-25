package main

import (
	"testing"
	"time"

	"verity-disk-builder/signedpackage"
)

func TestEachChangedInputPutsAPackageOutOfDate(t *testing.T) {
	built := time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC)
	statement := signedpackage.Statement{Commit: "head", Versions: map[string]string{"go": "go1.27.5"}, Built: built}
	for _, check := range []struct {
		head, version string
		notBefore     time.Time
		upToDate      bool
	}{
		{"head", "go1.27.5", built, true},
		{"newer", "go1.27.5", built, false},
		{"head", "go1.27.6", built, false},
		{"head", "go1.27.5", built.Add(time.Second), false},
	} {
		reason := whyOutOfDate(statement, check.head, map[string]string{"go": check.version}, &check.notBefore)
		if (reason == "") != check.upToDate {
			t.Errorf("The check %+v gave the reason %q.", check, reason)
		}
	}
}
