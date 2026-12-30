package gpgv

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The faked system time at dates each key and signature that the command makes.
func gpg(t *testing.T, home, at string, arguments ...string) string {
	t.Helper()
	command := exec.Command("gpg", append([]string{"--homedir", home, "--batch", "--quiet", "--pinentry-mode", "loopback", "--passphrase", "", "--faked-system-time", at + "!"}, arguments...)...)
	var failed strings.Builder
	command.Stderr = &failed
	written, err := command.Output()
	if err != nil {
		t.Fatalf("gpg %v failed with %v and wrote %s.", arguments, err, failed.String())
	}
	return string(written)
}

// newKey makes a signing key in a new home, created at the start of 2020, and returns the home.
func newKey(t *testing.T, expiry string) string {
	t.Helper()
	home, err := os.MkdirTemp("", "gpg")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		exec.Command("gpgconf", "--homedir", home, "--kill", "all").Run()
		os.RemoveAll(home)
	})
	gpg(t, home, "20200101T000000", "--quick-generate-key", "test@example.org", "ed25519", "sign", expiry)
	return home
}

func export(t *testing.T, home, file string) string {
	t.Helper()
	if err := os.WriteFile(file, []byte(gpg(t, home, "20200102T000000", "--armor", "--export")), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestDetachedRefusesRevokedAndExpiredSignatures(t *testing.T) {
	work := t.TempDir()
	data := filepath.Join(work, "data")
	if err := os.WriteFile(data, []byte("release"), 0o600); err != nil {
		t.Fatal(err)
	}
	sign := func(home, at, name string, options ...string) string {
		signature := filepath.Join(work, name)
		gpg(t, home, at, append(options, "--output", signature, "--detach-sign", data)...)
		return signature
	}

	current := newKey(t, "never")
	currentKeys := export(t, current, filepath.Join(work, "current.asc"))
	if err := Detached(currentKeys, sign(current, "20200601T000000", "good"), data); err != nil {
		t.Errorf("A current key's signature failed: %v.", err)
	}
	if err := Detached(currentKeys, sign(current, "20200601T000000", "lapsed", "--default-sig-expire", "1d"), data); err == nil {
		t.Error("An expired signature passed.")
	}

	expiring := newKey(t, "1y")
	// The keys file states the expiry at the start of 2021, and a later extension lets the key sign after it.
	expiringKeys := export(t, expiring, filepath.Join(work, "expiring.asc"))
	if err := Detached(expiringKeys, sign(expiring, "20200601T000000", "before"), data); err != nil {
		t.Errorf("A signature from before the key's expiry failed: %v.", err)
	}
	gpg(t, expiring, "20200601T000000", "--quick-set-expire",
		strings.Split(strings.Split(gpg(t, expiring, "20200102T000000", "--with-colons", "--list-keys"), "\nfpr:::::::::")[1], ":")[0], "10y")
	if err := Detached(expiringKeys, sign(expiring, "20220601T000000", "after"), data); err == nil {
		t.Error("A signature from after the key's expiry passed.")
	}

	revoked := newKey(t, "never")
	signature := sign(revoked, "20200601T000000", "revoked")
	certificates, err := filepath.Glob(revoked + "/openpgp-revocs.d/*.rev")
	if err != nil || len(certificates) != 1 {
		t.Fatalf("The home holds the revocation certificates %v, with the error %v.", certificates, err)
	}
	certificate, err := os.ReadFile(certificates[0])
	if err != nil {
		t.Fatal(err)
	}
	// gpg writes a colon before the armor, which keeps a plain import of the file from revoking the key.
	armor := filepath.Join(work, "revocation.asc")
	if err := os.WriteFile(armor, []byte(strings.Replace(string(certificate), ":-----BEGIN", "-----BEGIN", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	gpg(t, revoked, "20200602T000000", "--import", armor)
	if err := Detached(export(t, revoked, filepath.Join(work, "revoked.asc")), signature, data); err == nil {
		t.Error("A revoked key's signature passed.")
	}
}

func TestCheckStatusCountsASignatureFromBeforeItsKeysExpiryAlone(t *testing.T) {
	const prefix = "[GNUPG:] NEWSIG\n[GNUPG:] "
	valid := func(signed string) string {
		return "\n[GNUPG:] VALIDSIG AAAA 2020-01-01 " + signed + " 0 4 0 22 8 00 BBBB\n"
	}
	for status, passes := range map[string]bool{
		prefix + "GOODSIG X a" + valid("300"):   true,
		prefix + "EXPKEYSIG X a" + valid("100"): true,
		prefix + "EXPKEYSIG X a" + valid("200"): false,
		prefix + "REVKEYSIG X a" + valid("100"): false,
		prefix + "EXPSIG X a" + valid("100"):    false,
		"[GNUPG:] NEWSIG\n":                     false,
	} {
		if err := checkStatus(status, "pub:e:255:22:X:1:200:::::\nfpr:::::::::BBBB:\n"); (err == nil) != passes {
			t.Errorf("The status %q gave %v.", status, err)
		}
	}
}
