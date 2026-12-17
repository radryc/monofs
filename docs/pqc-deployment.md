# Post-Quantum Deployment Coverage

This document records where post-quantum cryptography is active, how the
Strata bootstrap and the demo/controller path provision it, and what is still
classical.

## 1. Coverage matrix

| Service / plane | PQC mechanism | Status |
| :--- | :--- | :--- |
| `monofs-router`, `monofs-server`, `monofs-fetcher`, `monofs-search`, `monofs-logquery`, `monofs-client` | TLS 1.3 + `X25519MLKEM768` / `SecP256r1MLKEM768` / `SecP384r1MLKEM1024` via `internal/transport` | **Active** |
| `guardian`, `doctor`, `lb`, `kvs` | TLS 1.3 + hybrid ML-KEM (`X25519MLKEM768`, `SecP256r1MLKEM768`, `SecP384r1MLKEM1024`) via `pqtls` applied to `tlsx` configs | **Active** |
| `atlas` (`atlasd`, `atlas-agent`, `atlas-gateway`, MonoFS store) | TLS 1.3 + hybrid ML-KEM via `internal/tlsconfig` + `monofs/pkg/pqtls` | **Active** |
| `kestrel` | TLS 1.3 + hybrid ML-KEM via `internal/tlsconfig` (Go 1.26 stdlib) | **Active** |
| `agent` (Python backend) | `STRATA_TLS_PQC=off\|preferred\|required` in `app/security/tls.py` (enforces TLS 1.3, configures ML-KEM groups on OpenSSL 3.5+, fails closed in `required` mode); signs workspace commits via `client-signing.json` | **Active** |
| MonoFS source pushes | Hybrid `Ed25519 + ML-DSA-65` signature | **Active** when a client signing key is configured; enforcement via `MONOFS_PQ_REQUIRE_COMMIT_SIG` |
| MonoFS at-rest archive keys | Hybrid `X25519 + ML-KEM-768` DEK wrapping | **Active** when `MONOFS_PQ_KEM_KEY_JSON` / `MONOFS_PQ_WRAPPED_DEK_B64` (or file equivalents) are configured |
| Packager `PKGRv2` envelopes | `HybridKEMKeyProvider` & `HybridKEMKeyRingProvider` (`X25519 + ML-KEM-768` + `HKDF-SHA3-256` + `AES-256-GCM`) | **Active** (`packager/pipeline/pqkem.go`) |
| `monofs-backup` | `--encryption pq-mlkem` (`pq-seal`/`pq-open`) and hybrid `Ed25519 + ML-DSA-65` manifest signing (`--pq-signing-key`, `--pq-verify-keys`) | **Active** (`pkg/backup/pqcrypto.go`) |
| MonoFS payload envelopes / content addresses | HKDF-SHA3-256, AES-256-GCM, SHA3-256 | **Active** in `pqcrypto` and `pkg/backup`; legacy CAS `_blobs/<sha256>` dual-read migration remains backward-compatible |
| Certificate authentication | X.509 leaf chain is ECDSA/Ed25519/RSA | Classical leaf certs; hybrid TLS protects session confidentiality and `Ed25519 + ML-DSA-65` provides quantum-safe commit/manifest authentication |
| Kubernetes Helm & `strata` CLI | `tls.pqc` (`--tls-pqc`), `pq.existingSecret` / `01-pq-secret.yaml`, `monofs-pqkey` in `strata-bootstrap` | **Active** |
| AWS ECS deployment (`aws/lib/strata-stack.ts`, `observability-stack.ts`) | `STRATA_TLS_PQC` (`tlsPqc`, default `preferred`) + `pqSecretArn` Secrets Manager injection for MonoFS router/fetcher | **Active** |

## 2. Strata bootstrap (`strata/scripts`, `start.sh`)

`scripts/lib/bootstrap-common.sh` now:

1. Generates a persistent `MONOFS_ENCRYPTION_KEY` (unchanged).
2. Runs `monofs-pqkey` (host binary, `go run ./cmd/monofs-pqkey`, or the
   `monofs-router` image) to generate:
   - `at-rest.kem.json` / `at-rest.kem.pub.json`
   - `at-rest.dek.wrapped` and `at-rest.dek.wrapped.b64`
   - `client-signing.json` / `client.pub.json`
   - `verifier.json`
3. Applies the `strata-pq` Kubernetes Secret.
4. Exports `STRATA_TLS_PQC` (default `preferred`) and
   `MONOFS_PQ_REQUIRE_COMMIT_SIG` (default `false`).

The rendered manifests mount these by `secretKeyRef`:

- Router: `MONOFS_PQ_KEM_KEY_JSON`, `MONOFS_PQ_WRAPPED_DEK_B64`,
  `MONOFS_PQ_VERIFY_KEYS_JSON`, `MONOFS_PQ_REQUIRE_COMMIT_SIG`.
- Fetcher: `MONOFS_PQ_KEM_KEY_JSON`, `MONOFS_PQ_WRAPPED_DEK_B64`.
- Agent workspace: `MONOFS_PQ_SIGNING_KEY_JSON`.

`STRATA_PQ_DISABLE=true` is the explicit opt-out; it leaves the legacy
plaintext encryption key and no PQ secret references (the refs are
`optional: true`, so pods still start).

## 3. Controller / demo path (`guardianctl`, `demo.sh`)

`guardianctl dev setup`, `dev init`, and `dev deploy` now:

1. Generate or reuse the PQ bundle under
   `stratatools/partitions/shared/secrets/pq/` via
   `bootstrap.EnsurePQSecrets`.
2. Publish it with the shared partition release, where intents reference it as
   `monofs-secret://shared/pq/...`.
3. Export base64 PQ values into the storage template environment
   (`MONOFS_PQ_KEM_KEY_B64`, `MONOFS_PQ_WRAPPED_DEK_B64_DATA`,
   `MONOFS_PQ_VERIFIER_B64`, `MONOFS_PQ_CLIENT_SIGNING_B64`).
4. Set `STRATA_TLS_PQC=preferred` in rendered manifests and in the
   `guardianctl.env` written by `dev mtls`.
5. `InjectMTLS` adds `STRATA_TLS_PQC` when it patches deployments, so
   Guardian/Doctor/LB/KVS negotiate the hybrid group once mTLS is enabled.

`demo-divisions/demo.sh` drives `start.sh` and `guardianctl`; it inherits the
same behavior. `demo-divisions/lib/common.sh` exports
`STRATA_TLS_PQC=preferred` for host-side `guardianctl` calls.

## 4. Environment variables

| Variable | Used by | Meaning |
| :--- | :--- | :--- |
| `STRATA_TLS_PQC` | all services | `off`, `preferred` (default when TLS is on), `required` |
| `MONOFS_PQ_KEM_KEY_JSON` / `MONOFS_PQ_KEM_KEY_FILE` | router, fetcher | ML-KEM private key |
| `MONOFS_PQ_WRAPPED_DEK_B64` / `MONOFS_PQ_WRAPPED_DEK_FILE` | router, fetcher | ML-KEM-wrapped archive DEK |
| `MONOFS_PQ_VERIFY_KEYS_JSON` / `MONOFS_PQ_VERIFY_KEYS_FILE` | router | Hybrid verifier key set |
| `MONOFS_PQ_SIGNING_KEY_JSON` / `MONOFS_PQ_SIGNING_KEY_FILE` | client | Hybrid commit signing key |
| `MONOFS_PQ_REQUIRE_COMMIT_SIG` | router | Reject unsigned source pushes |
| `STRATA_PQ_DISABLE` | bootstrap | Explicitly opt out of PQ key provisioning |

## 5. Remaining boundaries

- **CAS**: existing `_blobs/<sha256>` keys remain SHA-256 while new `pqcrypto` content addresses support `sha3-256:<hex>` via a dual-read migration path.
- **Certificate authentication**: provision ML-DSA X.509 certificates once Go `crypto/x509` and cluster PKI toolchains (cert-manager / SPIFFE) standardize them; hybrid ML-KEM TLS protects session confidentiality and `Ed25519 + ML-DSA-65` commit/manifest signatures cover the quantum-safe authentication leg today.
- **Agent OpenSSL runtime**: Python Agent requires OpenSSL 3.5+ (`SSLContext.set_groups`) for wire-level ML-KEM negotiation and fails closed when `STRATA_TLS_PQC=required` is set on older OpenSSL runtimes.
