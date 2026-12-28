# Development

You need [Go](https://go.dev/dl/), in the version that `go.mod` names or later.

```bash
make build             # gives bin/lgta
make test              # unit tests
make test-integration  # also the tests that need Docker or the network
make lint              # needs golangci-lint
make fmt
```

To install your build:

```bash
mkdir -p ~/.local/bin
install bin/lgta ~/.local/bin/
```

If `lgta --help` is then not found, add `~/.local/bin` to your `PATH`.

## Releases

A pushed tag with a full version, such as `v0.2.0`, makes the CI build and publish a release. Its files:

| File                      | What is in it                                                                         |
| ------------------------- | ------------------------------------------------------------------------------------- |
| `lgta_v0.2.0_linux_amd64` | The program itself, not packed. Also `linux_arm64`, `darwin_amd64` and `darwin_arm64` |
| `checksums.txt`           | The SHA-256 of each file, as `sha256sum` writes it                                    |
| `checksums.txt.sig`       | The Ed25519 signature of `checksums.txt`: 64 bytes, not encoded                       |

`lgta update` accepts only a release with a right signature. The names in `checksums.txt` carry the version, so the
signature covers it too. `install.sh` checks the signature too if there is OpenSSL 3 or later, and otherwise only the
checksum.

The private key is the secret `RELEASE_SIGNING_KEY` of the repository, and the public one is in
`internal/update/update.go` and `install.sh`. The CI refuses to release when they do not belong together. Nothing else
is ever signed with this key. If it is lost or leaks, users have to install the next release by hand. To make a key
pair:

```bash
openssl genpkey -algorithm ed25519 -out key.pem
openssl pkey -in key.pem -pubout -outform DER | tail -c 32 | base64  # the public key
gh secret set RELEASE_SIGNING_KEY < key.pem
```

To try a release without publishing it:

```bash
goreleaser release --snapshot --clean --skip=sign
```
