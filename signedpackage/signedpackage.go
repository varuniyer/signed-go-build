// Package signedpackage publishes files to S3 under a KMS signature that states what each was built from.
package signedpackage

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"verity-disk-builder/aws"
	"verity-disk-builder/digest"
)

// A Statement says what a package's file was built from. Its signature covers its JSON bytes.
type Statement struct {
	Name     string            `json:"name"`
	Commit   string            `json:"commit"`
	Versions map[string]string `json:"versions"`
	Built    time.Time         `json:"built"`
	SHA256   string            `json:"sha256"`
}

// A signedStatement is the form of a package's latest object.
type signedStatement struct {
	Statement []byte `json:"statement"`
	Signature []byte `json:"signature"`
}

// A Store holds packages in a bucket, under the signatures of one ECC_NIST_P256 KMS key.
type Store struct {
	Client           aws.Client
	Bucket, KeyAlias string
}

func latestKey(name string) string { return name + "/latest" }

func fileKey(statement Statement) string { return statement.Name + "/" + statement.SHA256 }

// Publish uploads the file and then makes it the package's latest, so that latest names only uploaded files.
func (s Store) Publish(statement Statement, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	sum := sha256.New()
	size, err := io.Copy(sum, file)
	if err != nil {
		return err
	}
	statement.SHA256 = digest.Hex(sum.Sum(nil))
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	// A key that already exists holds these bytes, because the key names their digest.
	if err := s.Client.PutObject(s.Bucket, fileKey(statement), file, size, statement.SHA256, true); err != nil && !errors.Is(err, aws.ErrExists) {
		return err
	}
	statementJSON, err := json.Marshal(statement)
	if err != nil {
		return err
	}
	statementSum := sha256.Sum256(statementJSON)
	var signed struct{ Signature []byte }
	if err := s.Client.Call("kms", "TrentService.Sign", map[string]any{"KeyId": s.KeyAlias, "Message": statementSum[:],
		"MessageType": "DIGEST", "SigningAlgorithm": "ECDSA_SHA_256"}, &signed); err != nil {
		return err
	}
	latestJSON, err := json.Marshal(signedStatement{statementJSON, signed.Signature})
	if err != nil {
		return err
	}
	return s.Client.PutObject(s.Bucket, latestKey(statement.Name), bytes.NewReader(latestJSON), int64(len(latestJSON)),
		digest.Of(latestJSON), false)
}

// Latest returns the statement of the package's latest file, once its signature verifies under the key.
func (s Store) Latest(name string) (Statement, error) {
	var statement Statement
	body, err := s.Client.GetObject(s.Bucket, latestKey(name))
	if err != nil {
		return statement, err
	}
	defer body.Close()
	var latest signedStatement
	if err := json.NewDecoder(io.LimitReader(body, 1<<20)).Decode(&latest); err != nil {
		return statement, err
	}
	var held struct{ PublicKey []byte }
	if err := s.Client.Call("kms", "TrentService.GetPublicKey", map[string]any{"KeyId": s.KeyAlias}, &held); err != nil {
		return statement, err
	}
	parsed, err := x509.ParsePKIXPublicKey(held.PublicKey)
	if err != nil {
		return statement, err
	}
	public, ok := parsed.(*ecdsa.PublicKey)
	if !ok {
		return statement, fmt.Errorf("The key %s must be an ECDSA key.", s.KeyAlias)
	}
	statementSum := sha256.Sum256(latest.Statement)
	if !ecdsa.VerifyASN1(public, statementSum[:], latest.Signature) {
		return statement, fmt.Errorf("The signature of the package %s failed verification.", name)
	}
	if err := json.Unmarshal(latest.Statement, &statement); err != nil {
		return statement, err
	}
	if statement.Name != name {
		return statement, fmt.Errorf("The package %s holds the statement of %s.", name, statement.Name)
	}
	return statement, nil
}

// Download writes the statement's file to the path, which it creates only once the bytes match the statement.
func (s Store) Download(statement Statement, path string) error {
	body, err := s.Client.GetObject(s.Bucket, fileKey(statement))
	if err != nil {
		return err
	}
	defer body.Close()
	partial, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	// The rename below leaves this removal without a file.
	defer os.Remove(partial.Name())
	defer partial.Close()
	sum := sha256.New()
	if _, err := io.Copy(io.MultiWriter(partial, sum), body); err != nil {
		return err
	}
	if digest.Hex(sum.Sum(nil)) != statement.SHA256 {
		return fmt.Errorf("The file of the package %s differs from its signed digest.", statement.Name)
	}
	if err := partial.Close(); err != nil {
		return err
	}
	return os.Rename(partial.Name(), path)
}
