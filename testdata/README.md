# Public test fixtures

`key.txt` and `.sops.yaml` contain a public, test-only Age identity/recipient. Existing generated documents and source examples contain invented values only. New integration tests generate encrypted documents in memory and commit them into temporary local Git repositories.

`pgp/private.asc` is an unprotected, test-only PGP private key for `fixture@example.invalid`. `pgp/values.yaml` is its encrypted fixture. Tests convert it into a temporary binary keyring and use embedded OpenPGP, without invoking GnuPG or reading the user's keyring.

`age/` holds one document per supported Age recipient type (X25519 via `key.txt`, hybrid, `ssh-ed25519`, `ssh-rsa`), encrypted by SOPS 3.13.3 with age v1.3.2 to prove that newer age releases still decrypt them. Do not regenerate them. `age/hybrid.txt` is a test-only hybrid identity. The SSH private keys are stored as hex-encoded PKCS #8 rather than PEM so secret scanners do not flag these public fixtures; tests write them out as PEM at runtime.

Never use these identities for real secrets. The test wrapper sets `SOPS_AGE_KEY_FILE` automatically.
