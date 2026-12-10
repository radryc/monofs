// Command monofs-pqkey manages the post-quantum key material used by MonoFS:
// hybrid Ed25519+ML-DSA-65 signing keys, X25519+ML-KEM-768 key-encapsulation
// keys, and ML-KEM-wrapped at-rest data-encryption keys.
//
// Examples:
//
//	monofs-pqkey gen-signing -id client-1 -out client-1.key.json -pub-out client-1.pub.json
//	monofs-pqkey gen-kem -id repo-1 -out repo-1.kem.json -pub-out repo-1.kem.pub.json
//	monofs-pqkey wrap-dek -pub repo-1.kem.pub.json -dek-hex "$MONOFS_ENCRYPTION_KEY" -out repo-1.dek.wrapped
//	monofs-pqkey unwrap-dek -key repo-1.kem.json -in repo-1.dek.wrapped
//	monofs-pqkey verifier -out verifier.json client-1.pub.json client-2.pub.json
//
// Secret key files are written with 0600 permissions. Treat the printed DEK
// hex as a secret.
package main

import (
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/radryc/monofs/internal/pqcrypto"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "gen-signing":
		genSigning(os.Args[2:])
	case "gen-kem":
		genKEM(os.Args[2:])
	case "wrap-dek":
		wrapDEK(os.Args[2:])
	case "unwrap-dek":
		unwrapDEK(os.Args[2:])
	case "verifier":
		verifier(os.Args[2:])
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "monofs-pqkey: unknown command %q\n\n", os.Args[1])
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: monofs-pqkey <command> [flags]

commands:
  gen-signing  generate a hybrid Ed25519+ML-DSA-65 signing key
  gen-kem      generate an X25519+ML-KEM-768 key-encapsulation key
  wrap-dek     wrap a 32-byte at-rest DEK to a KEM public key
  unwrap-dek   unwrap an at-rest DEK with a KEM private key
  verifier     assemble a router verifier key set from public keys`)
	os.Exit(2)
}

func genSigning(args []string) {
	fs := flag.NewFlagSet("gen-signing", flag.ExitOnError)
	id := fs.String("id", "", "key id (required)")
	out := fs.String("out", "", "private key output path (required)")
	pubOut := fs.String("pub-out", "", "public key output path")
	_ = fs.Parse(args)
	require(*id != "", "-id is required")
	require(*out != "", "-out is required")

	signer, err := pqcrypto.GenerateSigner(*id)
	requireErr(err)
	requireErr(pqcrypto.SaveSignerFile(*out, signer))
	if *pubOut != "" {
		pub, err := signer.PublicKey()
		requireErr(err)
		requireErr(pqcrypto.SaveVerifierFile(*pubOut, []*pqcrypto.HybridPublicKey{pub}))
	}
	fmt.Printf("wrote signing key %q to %s\n", *id, *out)
}

func genKEM(args []string) {
	fs := flag.NewFlagSet("gen-kem", flag.ExitOnError)
	id := fs.String("id", "", "key id (required)")
	out := fs.String("out", "", "private key output path (required)")
	pubOut := fs.String("pub-out", "", "public key output path")
	_ = fs.Parse(args)
	require(*id != "", "-id is required")
	require(*out != "", "-out is required")

	key, err := pqcrypto.GenerateKEMKeyPair(*id)
	requireErr(err)
	requireErr(pqcrypto.SaveKEMKeyFile(*out, key))
	pub, err := key.PublicKey()
	requireErr(err)
	if *pubOut != "" {
		requireErr(pqcrypto.SaveKEMPublicKeyFile(*pubOut, pub))
	}
	fmt.Printf("wrote KEM key %q to %s\n", *id, *out)
}

func wrapDEK(args []string) {
	fs := flag.NewFlagSet("wrap-dek", flag.ExitOnError)
	pubPath := fs.String("pub", "", "KEM public key file (required)")
	out := fs.String("out", "", "wrapped DEK output path (required)")
	dekHex := fs.String("dek-hex", "", "existing 32-byte DEK as hex; empty generates a new one")
	_ = fs.Parse(args)
	require(*pubPath != "", "-pub is required")
	require(*out != "", "-out is required")

	pub, err := pqcrypto.LoadKEMPublicKeyFile(*pubPath)
	requireErr(err)

	var dek []byte
	if strings.TrimSpace(*dekHex) == "" {
		dek, err = pqcrypto.GenerateDEK()
		requireErr(err)
	} else {
		dek, err = hex.DecodeString(strings.TrimSpace(*dekHex))
		requireErr(err)
		require(len(dek) == pqcrypto.DEKSize, "DEK must be 32 bytes")
	}
	wrapped, err := pub.SealDEK(dek)
	requireErr(err)
	requireErr(pqcrypto.SaveWrappedDEKFile(*out, wrapped))
	fmt.Printf("wrapped DEK written to %s\n", *out)
	fmt.Printf("plaintext DEK (secret): %s\n", hex.EncodeToString(dek))
}

func unwrapDEK(args []string) {
	fs := flag.NewFlagSet("unwrap-dek", flag.ExitOnError)
	keyPath := fs.String("key", "", "KEM private key file (required)")
	in := fs.String("in", "", "wrapped DEK file (required)")
	_ = fs.Parse(args)
	require(*keyPath != "", "-key is required")
	require(*in != "", "-in is required")

	dek, err := pqcrypto.ResolveKEMDEK(*keyPath, *in)
	requireErr(err)
	fmt.Println(hex.EncodeToString(dek))
}

func verifier(args []string) {
	fs := flag.NewFlagSet("verifier", flag.ExitOnError)
	out := fs.String("out", "", "verifier key set output path (required)")
	_ = fs.Parse(args)
	require(*out != "", "-out is required")
	require(len(fs.Args()) > 0, "at least one public key file is required")

	keys := make([]*pqcrypto.HybridPublicKey, 0, len(fs.Args()))
	for _, path := range fs.Args() {
		v, err := pqcrypto.LoadVerifierFile(path)
		requireErr(err)
		keys = append(keys, v.PublicKeys()...)
	}
	requireErr(pqcrypto.SaveVerifierFile(*out, keys))
	fmt.Printf("wrote %d verifier key(s) to %s\n", len(keys), *out)
}

func require(ok bool, message string) {
	if !ok {
		fmt.Fprintln(os.Stderr, "monofs-pqkey: "+message)
		os.Exit(2)
	}
}

func requireErr(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "monofs-pqkey: "+err.Error())
		os.Exit(1)
	}
}
