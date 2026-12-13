# rcrypt

Standalone, rclone-crypt compatible CLI for streaming file encryption and decryption, filename transformation, zero-key header inspection, and credential generation, with customizable file header magic.

## Features

- **Wire-compatible with `rclone crypt`:**
  - Key derivation via `scrypt` (`N=16384, r=8, p=1`, optional `password2` salt)
  - Constant-memory 64 KiB chunked `XSalsa20-Poly1305` (`NaCl secretbox`) with 24-byte little-endian counter nonce
  - Note: matching `rclone crypt`, blocks are authenticated individually with no end-of-stream marker or total length field — truncation at a 64 KiB block boundary (including a header-only stream) cannot be detected by `rcrypt` alone and requires an outer size or hash check when used for backups
  - Random-access partial decryption via `--range START-END` or `--range START-`
  - Filename encryption in `standard` (`AES-256-EME` + `PKCS#7` with `base32`, `base64`, or `base32768`), `obfuscate`, and `off` (suffix) modes
  - Reads plaintext and `RCLONE_ENCRYPT_V0:` encrypted `rclone.conf` files directly via `--remote`
- **Customizable file header magic:**
  - Defaults to rclone's 8-byte `RCLONE\x00\x00`
  - Override with `--magic <string>`, `--magic-hex <hex>`, `--no-magic`, `RCRYPT_MAGIC`, `RCRYPT_MAGIC_HEX`, or `magic_hex` in a keyfile (0..1024 bytes; 0 bytes produces a 24-byte nonce-only header)
  - Note: custom header magic provides format framing and header disguise, **not** cryptographic domain separation (cipher keys are derived identically to rclone crypt)
- **Zero-key header inspection (`inspect`):**
  - Verifies expected header magic, extracts the 24-byte nonce, and computes exact plaintext size and block count without needing credentials (with 0-byte magic, validates header length and block framing only)
- **Safe file handling:**
  - Atomic regular-file writes via `0600` temp files in the target directory (no partial files left behind on error or interruption)
  - Path-traversal protection on `-N` (`--decrypt-name`)
  - Empty passwords are supported without extra flags (matching rclone's all-zero derived key) and always emit a prominent warning to `stderr`

## Build

```bash
go build -o rcrypt ./cmd/rcrypt
```

## Commands

| Command | Aliases | Purpose |
| --- | --- | --- |
| `rcrypt encrypt [FILE]` | `enc`, `e` | Encrypt a file or `stdin` stream |
| `rcrypt decrypt [FILE]` | `dec`, `d` | Decrypt a file or `stdin` stream (supports `--range`) |
| `rcrypt name <enc\|dec> <PATH>` | `n` | Encrypt or decrypt filenames and directory paths (`--dir`) |
| `rcrypt inspect [FILE]` | `info` | Inspect header magic, nonce, and exact plaintext size (`--json`) |
| `rcrypt keygen` | `kg` | Generate CSPRNG credentials (`text`, `rclone`, `env`, `json`) or a `0600` keyfile (`-o`) |

## Credential Precedence

Credentials are resolved as atomic bundles (values from different sources are never mixed):

1. `--remote <NAME>` (`-r`) with `--rclone-conf` (`-c`, defaults to `$RCLONE_CONFIG`, `$XDG_CONFIG_HOME/rclone/rclone.conf`, or `~/.config/rclone/rclone.conf`)
2. `--keyfile <PATH>` (`-k`) standalone JSON keyfile
3. Environment variables: `RCRYPT_PASSWORD` (even if set to `""`) and optional `RCRYPT_SALT`
4. Interactive `/dev/tty` prompt (leaves `stdin` free for piped data)

Header magic precedence: `--magic`/`--magic-hex`/`--no-magic` > `RCRYPT_MAGIC`/`RCRYPT_MAGIC_HEX` > keyfile `magic_hex` > default (`RCLONE\x00\x00`). Setting `RCRYPT_MAGIC=""` or `RCRYPT_MAGIC_HEX=""` explicitly selects 0-byte magic.

## Examples

```bash
# Generate a 256-bit standalone keyfile (mode 0600) with custom magic (or --no-magic for 0-byte magic)
rcrypt keygen --magic-hex cafebabe -o ~/.config/rcrypt/backup.key
rcrypt keygen --no-magic -o ~/.config/rcrypt/nomagic.key

# Encrypt and decrypt using the keyfile
rcrypt enc -k ~/.config/rcrypt/backup.key archive.tar -o archive.enc
rcrypt inspect -k ~/.config/rcrypt/backup.key archive.enc
rcrypt dec -k ~/.config/rcrypt/backup.key archive.enc -o archive.tar

# Decrypt a file and restore its original filename using an rclone.conf remote
rcrypt dec -N --remote gdrive-crypt 3k8j29a8f7s6d5f4

# Decrypt a specific inclusive byte range from a large encrypted archive
rcrypt dec --range 0-1048575 --remote gdrive-crypt bigfile.enc > head.bin

# Decode an encrypted path from a remote listing
rcrypt name dec --remote gdrive-crypt "7a8s9d7f/3k8j29a8f7s6d5f4"

# Stream via stdin/stdout using environment variables
RCRYPT_PASSWORD="my-password" RCRYPT_SALT="my-salt" rcrypt enc < plain.bin > cipher.bin
```

## Standalone Keyfile Format

```json
{
  "password": "...",
  "salt": "...",
  "magic_hex": "cafebabe",
  "name_encryption": "standard",
  "name_encoding": "base32",
  "dir_name_encryption": true,
  "suffix": ".bin"
}
```

Omit `magic_hex` (or set it to `null`) to use the default 8-byte `RCLONE\x00\x00` header; set `"magic_hex": ""` to explicitly configure 0-byte (nonce-only) header magic.
