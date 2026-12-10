# Post-Quantum Deployment Coverage

This document records where post-quantum cryptography is active, how the
Strata bootstrap and the demo/controller path provision it, and what is still
classical.

## 1. Coverage matrix

| Service / plane | PQC mechanism | Status |
| :--- | :--- | :--- |
| `monofs-router`, `monofs-server`, `monofs-fetcher`, `monofs-search`, `monofs-logquery`, `monofs-client` | TLS 1.3 + `X25519MLKEM768` via `internal/transport` | Active |
| `guardian`, `doctor`, `lb`, `kvs` | TLS 1.3 + `X25519MLKEM768` via `pqtls` applied to their `tlsx` configs | Active |
| MonoFS source pushes | Hybrid Ed25519 + ML-DSA-65 signature | Active when a client signing key is configured; enforcement via `MONOFS_PQ_REQUIRE_COMMIT_SIG` |
| MonoFS at-rest archive keys | Hybrid X25519 + ML-KEM-768 DEK wrapping | Active when `MONOFS_PQ_KEM_KEY_JSON` / `MONOFS_PQ_WRAPPED_DEK_B64` (or the file equivalents) are configured |
| MonoFS payload envelopes / content addresses | HKDF-SHA3-256, AES-256-GCM, SHA3-256 | Available; the packager archive envelope and CAS key migration are still pending |
| Certificate authentication | X.509 chain is still Ed25519/ECDSA/RSA | Classical. Hybrid TLS protects session confidentiality, not certificate authentication. |
| AWS ECS deployment (`aws/lib/strata-stack.ts`) | `MONOFS_ENCRYPTION_KEY` only | **Not yet PQC.** This is the remaining deployment gap. |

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

## 5. Remaining work

- **AWS ECS**: generate the PQ bundle during `guardianctl aws init` (or a
  one-shot ECS task) and inject the same environment variables into the task
  definitions. Today AWS still receives only `MONOFS_ENCRYPTION_KEY`.
- **CAS**: migrate `_blobs/<sha256>` to a multihash-style address before
  switching new writes to SHA3-256.
- **Packager archives**: replace the static-key ChaCha20-Poly1305 archive
  envelope with the `pqcrypto` AES-256-GCM + HKDF-SHA3 envelope (the archive
  key is already transported post-quantum).
- **Certificate authentication**: provision ML-DSA certificates once the
  toolchain supports them; hybrid TLS alone does not authenticate the peer
  against a quantum adversary.
