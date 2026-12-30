// Package gpgv checks OpenPGP signatures with gpg and gpgv.
package gpgv

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// The command's standard error goes to the console, so its log holds what gpg and gpgv report.
func standardOutput(command *exec.Cmd) (string, error) {
	command.Stderr = os.Stderr
	written, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("%s: %w", strings.Join(command.Args, " "), err)
	}
	return string(written), nil
}

// checkStatus fails unless the status lines of gpgv report a signature that counts. listing is what
// "gpg --with-colons --show-keys" prints for the keys. gpgv succeeds on a revoked or expired key's signature, which
// checkStatus refuses unless the key expired after signing.
func checkStatus(status, listing string) error {
	// expiries holds the expiry time of each key and subkey that has one.
	expiries := map[string]int64{}
	// A key line holds its expiry time, or an empty field, and the fingerprint line after it names the key.
	var lastKeyExpiry int64
	lastKeyHasExpiry := false
	for _, line := range strings.Split(listing, "\n") {
		fields := strings.Split(line, ":")
		switch {
		case len(fields) > 6 && (fields[0] == "pub" || fields[0] == "sub"):
			if lastKeyHasExpiry = fields[6] != ""; lastKeyHasExpiry {
				var err error
				if lastKeyExpiry, err = strconv.ParseInt(fields[6], 10, 64); err != nil {
					return err
				}
			}
		case len(fields) > 9 && fields[0] == "fpr" && lastKeyHasExpiry:
			expiries[fields[9]] = lastKeyExpiry
		}
	}
	counted := 0
	// gpgv states GOODSIG or EXPKEYSIG for a signature before its VALIDSIG line.
	hasVerdict, keyExpired := false, false
	for _, line := range strings.Split(status, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "[GNUPG:]" {
			continue
		}
		switch keyword := fields[1]; keyword {
		case "NEWSIG":
			hasVerdict = false
		case "GOODSIG", "EXPKEYSIG":
			hasVerdict, keyExpired = true, keyword == "EXPKEYSIG"
		case "REVKEYSIG", "EXPSIG", "BADSIG":
			return errors.New("gpgv reports " + strings.Join(fields[1:], " "))
		case "VALIDSIG":
			// The first argument is the signing key's fingerprint, the third is the signing time, and the last is the
			// primary key's fingerprint.
			if len(fields) < 12 {
				return errors.New("gpgv reports a short VALIDSIG")
			}
			signingTime, err := strconv.ParseInt(fields[4], 10, 64)
			if err != nil {
				return err
			}
			if !hasVerdict {
				return errors.New("gpgv reports a valid signature of " + fields[2] + " without a verdict")
			}
			if keyExpired {
				expiry, hasExpiry := expiries[fields[2]]
				if primaryExpiry, primaryHasExpiry := expiries[fields[len(fields)-1]]; primaryHasExpiry && (!hasExpiry || primaryExpiry < expiry) {
					expiry, hasExpiry = primaryExpiry, true
				}
				if !hasExpiry || signingTime >= expiry {
					return errors.New("the key " + fields[2] + " had expired when it signed")
				}
			}
			counted++
		}
	}
	if counted == 0 {
		return errors.New("gpgv reports zero valid signatures")
	}
	return nil
}

// gpgv reads a binary keyring alone, so verify dearmors the keys into one in a directory that it removes.
func verify(keys string, arguments ...string) error {
	directory, err := os.MkdirTemp("", "keyring")
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	armored, err := os.Open(keys)
	if err != nil {
		return err
	}
	defer armored.Close()
	keyring := filepath.Join(directory, "keyring.gpg")
	environment := append(os.Environ(), "GNUPGHOME="+directory)
	dearmor := exec.Command("gpg", "--output", keyring, "--dearmor")
	dearmor.Env = environment
	dearmor.Stdin = armored
	if _, err := standardOutput(dearmor); err != nil {
		return err
	}
	status, err := standardOutput(exec.Command("gpgv", append([]string{"--status-fd", "1", "--keyring", keyring}, arguments...)...))
	if err != nil {
		return err
	}
	list := exec.Command("gpg", "--batch", "--with-colons", "--show-keys", keys)
	list.Env = environment
	listing, err := standardOutput(list)
	if err != nil {
		return err
	}
	return checkStatus(status, listing)
}

// Detached fails unless the signature file covers the data file under one of the keys of the armored file.
func Detached(keys, signature, data string) error { return verify(keys, signature, data) }

// Cleartext writes the text of a cleartext-signed file to textFile, and fails unless one of the keys signed it.
func Cleartext(keys, signedFile, textFile string) error {
	return verify(keys, "--output", textFile, signedFile)
}
