package decrypt

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/zekihan/external-secrets-sops/internal/testutil"
)

func TestAgeAndIntegrity(t *testing.T) {
	encrypted := testutil.Encrypt(t, "canary: fixture-only-value\n")
	plain, err := (SOPS{}).Decrypt(t.Context(), encrypted)
	if err != nil || !bytes.Contains(plain, []byte("fixture-only-value")) {
		t.Fatal("Age decrypt failed")
	}
	tampered := bytes.Replace(encrypted, []byte("canary:"), []byte("changed:"), 1)
	if _, err = (SOPS{}).Decrypt(t.Context(), tampered); err == nil {
		t.Fatal("tampering accepted")
	}
	t.Setenv("SOPS_AGE_KEY_FILE", t.TempDir()+"/missing")
	t.Setenv("SOPS_AGE_KEY", "")
	t.Setenv("SOPS_AGE_KEY_CMD", "")
	if err = os.Unsetenv("SOPS_AGE_KEY_CMD"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, err = (SOPS{}).Decrypt(t.Context(), encrypted); err == nil {
		t.Fatal("missing key accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = (SOPS{}).Decrypt(ctx, encrypted); err == nil {
		t.Fatal("cancel ignored")
	}
	if _, err = (SOPS{}).Decrypt(t.Context(), []byte("plain: text")); err == nil {
		t.Fatal("plaintext accepted")
	}
}
func TestPGP(t *testing.T) {
	t.Setenv("GNUPGHOME", t.TempDir())
	t.Setenv("SOPS_PGP_FP", "")
	// SOPS' in-process PGP reader accepts an explicitly configured private keyring.
	key, err := os.ReadFile("../../testdata/pgp/private.asc")
	if err != nil {
		t.Fatal(err)
	}
	entities, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(key))
	if err != nil {
		t.Fatal(err)
	}
	var ring bytes.Buffer
	for _, entity := range entities {
		if err = entity.SerializePrivate(&ring, nil); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	if err = os.WriteFile(dir+"/secring.gpg", ring.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOPS_GPG_EXEC", "/nonexistent")
	t.Setenv("GNUPGHOME", dir)
	encrypted, err := os.ReadFile("../../testdata/pgp/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := (SOPS{}).Decrypt(t.Context(), encrypted)
	if err != nil || !bytes.Contains(plain, []byte("pgp-fixture")) {
		t.Fatalf("PGP fixture failed: %v", err)
	}
}

// testdata/age holds documents that SOPS 3.13.3 encrypted with age v1.3.2,
// before age v1.4.0 deprecated parsing X25519 and SSH recipients. Each must
// still pass policy and decrypt to the same plaintext with only its own key.
func TestAgeKeyTypeFixtures(t *testing.T) {
	const dir = "../../testdata/age/"
	for _, tc := range []struct{ name, env, key string }{
		{"x25519", "SOPS_AGE_KEY_FILE", "../../testdata/key.txt"},
		{"hybrid", "SOPS_AGE_KEY_FILE", dir + "hybrid.txt"},
		{"ssh-ed25519", "SOPS_AGE_SSH_PRIVATE_KEY_FILE", dir + "ssh-ed25519.pkcs8.hex"},
		{"ssh-rsa", "SOPS_AGE_SSH_PRIVATE_KEY_FILE", dir + "ssh-rsa.pkcs8.hex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := tc.key
			if strings.HasSuffix(key, ".hex") {
				key = sshKeyFile(t, key)
			}
			t.Setenv("SOPS_AGE_KEY_FILE", "")
			if err := os.Unsetenv("SOPS_AGE_KEY_FILE"); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv(tc.env, key)
			encrypted, err := os.ReadFile(dir + tc.name + ".yaml")
			if err != nil {
				t.Fatal(err)
			}
			want := "canary: age-" + tc.name + "-fixture\n"
			plain, err := (SOPS{}).Decrypt(t.Context(), encrypted)
			if err != nil || string(plain) != want {
				t.Fatalf("got %q, %v; want %q", plain, err, want)
			}
		})
	}
}

// sshKeyFile writes a hex PKCS #8 fixture key as the PEM file SOPS reads.
func sshKeyFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	der, err := hex.DecodeString(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "id")
	key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err = os.WriteFile(file, key, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestWrongAgeIdentity(t *testing.T) {
	encrypted := testutil.Encrypt(t, "value: protected")
	wrong, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	keyFile := t.TempDir() + "/age.txt"
	if err = os.WriteFile(keyFile, []byte(wrong.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SOPS_AGE_KEY_FILE", keyFile)
	t.Setenv("SOPS_AGE_KEY", wrong.String())
	t.Setenv("SOPS_AGE_KEY_CMD", "")
	if err = os.Unsetenv("SOPS_AGE_KEY_CMD"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if _, err = (SOPS{}).Decrypt(t.Context(), encrypted); err == nil {
		t.Fatal("wrong Age identity accepted")
	}
}
func TestBackendPanicIsContained(t *testing.T) {
	encrypted := testutil.Encrypt(t, "value: protected")
	t.Setenv("SOPS_AGE_KEY_CMD", "")
	if _, err := (SOPS{}).Decrypt(t.Context(), encrypted); err == nil {
		t.Fatal("broken key command accepted")
	}
}

type cancelAfterCheck struct {
	context.Context
	cancel context.CancelFunc
}

func (ctx cancelAfterCheck) Err() error {
	err := ctx.Context.Err()
	ctx.cancel()
	return err
}

func TestDecryptSkipsKeyRecoveryAfterCancellation(t *testing.T) {
	encrypted := testutil.Encrypt(t, "value: fixture\n")
	marker := filepath.Join(t.TempDir(), "key-command-ran")
	t.Setenv("ESS_TEST_KEY_COMMAND_MARKER", marker)
	t.Setenv("SOPS_AGE_KEY_CMD", `sh -c ': > "$ESS_TEST_KEY_COMMAND_MARKER"'`)
	if _, err := (SOPS{}).Decrypt(t.Context(), encrypted); err != nil {
		t.Fatalf("control decrypt failed: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatalf("key command did not create its marker: %v", err)
	}

	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Deliver cancellation just after Decrypt's initial context check.
	ctx := cancelAfterCheck{Context: parent, cancel: cancel}
	plain, err := (SOPS{}).Decrypt(ctx, encrypted)
	if plain != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation without plaintext, got %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected the key command marker to be absent, got %v", err)
	}
}
