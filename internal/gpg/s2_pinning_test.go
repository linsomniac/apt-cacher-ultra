package gpg

import (
	"bytes"
	"context"
	"crypto"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	pgperrors "github.com/ProtonMail/go-crypto/openpgp/errors"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// clearsignWithKey produces a clearsigned message signed by priv (primary
// key or subkey). When includeFPR is false, subpacket 33 (IssuerFingerprint)
// is omitted so the packet carries only the legacy 8-byte issuer key ID.
func clearsignWithKey(t *testing.T, priv *packet.PrivateKey, includeFPR bool, plaintext []byte) []byte {
	t.Helper()
	if !includeFPR {
		origFP := priv.PublicKey.Fingerprint
		priv.PublicKey.Fingerprint = nil
		defer func() { priv.PublicKey.Fingerprint = origFP }()
	}
	return clearsignWith(t, &openpgp.Entity{PrivateKey: priv}, plaintext)
}

// detachSignWithKey produces an armored detached binary signature signed by
// priv (primary key or subkey). When includeFPR is false, subpacket 33 is
// omitted so the packet carries only the legacy 8-byte issuer key ID.
func detachSignWithKey(t *testing.T, priv *packet.PrivateKey, includeFPR bool, plaintext []byte) []byte {
	t.Helper()
	if !includeFPR {
		origFP := priv.PublicKey.Fingerprint
		priv.PublicKey.Fingerprint = nil
		defer func() { priv.PublicKey.Fingerprint = origFP }()
	}
	id := priv.PublicKey.KeyId
	sig := &packet.Signature{
		Version:      4,
		SigType:      packet.SigTypeBinary,
		PubKeyAlgo:   priv.PublicKey.PubKeyAlgo,
		Hash:         crypto.SHA256,
		CreationTime: time.Now(),
		IssuerKeyId:  &id,
	}
	if len(priv.PublicKey.Fingerprint) > 0 {
		sig.IssuerFingerprint = priv.PublicKey.Fingerprint
	}
	cfg := &packet.Config{DefaultHash: crypto.SHA256, Time: time.Now}
	h, err := sig.PrepareSign(cfg)
	if err != nil {
		t.Fatalf("PrepareSign: %v", err)
	}
	if _, err := h.Write(plaintext); err != nil {
		t.Fatalf("hash write: %v", err)
	}
	if err := sig.Sign(h, priv, cfg); err != nil {
		t.Fatalf("sig.Sign: %v", err)
	}
	var raw bytes.Buffer
	if err := sig.Serialize(&raw); err != nil {
		t.Fatalf("sig.Serialize: %v", err)
	}
	return armorSignature(t, raw.Bytes())
}

// clearsignSpoofingIssuer signs plaintext with signerPriv while stamping
// claimedFPR as subpacket 33 (IssuerFingerprint) and claimedKeyID as
// subpacket 16 (IssuerKeyId). Used to test that S2 binds verification
// strictly to the key owning claimedFPR even when another key shares
// claimedKeyID.
func clearsignSpoofingIssuer(t *testing.T, signerPriv *packet.PrivateKey, claimedFPR []byte, claimedKeyID uint64, plaintext []byte) []byte {
	t.Helper()
	origFP := signerPriv.PublicKey.Fingerprint
	origID := signerPriv.PublicKey.KeyId
	signerPriv.PublicKey.Fingerprint = claimedFPR
	signerPriv.PublicKey.KeyId = claimedKeyID
	defer func() {
		signerPriv.PublicKey.Fingerprint = origFP
		signerPriv.PublicKey.KeyId = origID
	}()
	return clearsignWith(t, &openpgp.Entity{PrivateKey: signerPriv}, plaintext)
}

// detachSignSpoofingIssuer is the detached twin of clearsignSpoofingIssuer.
func detachSignSpoofingIssuer(t *testing.T, signerPriv *packet.PrivateKey, claimedFPR []byte, claimedKeyID uint64, plaintext []byte) []byte {
	t.Helper()
	origFP := signerPriv.PublicKey.Fingerprint
	origID := signerPriv.PublicKey.KeyId
	signerPriv.PublicKey.Fingerprint = claimedFPR
	signerPriv.PublicKey.KeyId = claimedKeyID
	defer func() {
		signerPriv.PublicKey.Fingerprint = origFP
		signerPriv.PublicKey.KeyId = origID
	}()
	return detachSignWithKey(t, signerPriv, true, plaintext)
}

// keyringFromEntities builds a Keyring directly from pre-built entities
// without re-serializing/re-parsing them, preserving patched KeyId fields
// used to construct deterministic 8-byte key-ID collisions.
func keyringFromEntities(ents []*openpgp.Entity, uncountable map[string]keyMarks) *Keyring {
	entries := make([]KeyringEntry, 0, len(ents))
	fps := make(map[string]struct{}, len(ents))
	for _, e := range ents {
		pFP := upperFP(e.PrimaryKey.Fingerprint)
		fps[pFP] = struct{}{}
		subFPs := make([]string, 0, len(e.Subkeys))
		for _, sub := range e.Subkeys {
			if sub.PublicKey != nil {
				sFP := upperFP(sub.PublicKey.Fingerprint)
				fps[sFP] = struct{}{}
				subFPs = append(subFPs, sFP)
			}
		}
		entries = append(entries, KeyringEntry{
			Entity:             e,
			PrimaryFingerprint: pFP,
			SubkeyFingerprints: subFPs,
		})
	}
	return &Keyring{
		entries:      entries,
		entities:     openpgp.EntityList(ents),
		fingerprints: fps,
		uncountable:  uncountable,
	}
}

// TestVerifier_ShortKeyID_PinnedSubkeyRejectsUnpinnedKeysOnSameEntity pins
// that [[trusted_signer]] fingerprint pinning is enforced per key/subkey on
// S2's short-keyid fallback (AllowShortKeyID=true), not merely per entity:
// when a pin names only one subkey of a multi-key entity, short-keyid-only
// signatures from an unpinned sibling subkey or the unpinned primary key of
// the same entity must be rejected with ErrUntrustedSigner (just as they are
// when subpacket 33 is present), and likewise an unpinned subkey must be
// rejected when only the primary key is pinned.
func TestVerifier_ShortKeyID_PinnedSubkeyRejectsUnpinnedKeysOnSameEntity(t *testing.T) {
	e := policyKey(t, "MultiKey", cfgEd25519)
	withSigningSubkey(t, e, cfgEd25519)
	sub1 := e.Subkeys[len(e.Subkeys)-1]
	withSigningSubkey(t, e, cfgEd25519)
	sub2 := e.Subkeys[len(e.Subkeys)-1]

	keyring := newKeyring(t, e)
	release := []byte(fakeReleasePlaintext)

	// Premise: clearsignWithKey(..., false, ...) really omits subpacket 33.
	if _, pkts := inlineParts(t, clearsignWithKey(t, sub1.PrivateKey, false, release)); len(pkts) != 1 || pkts[0].fpr != nil {
		t.Fatalf("test premise: expected 1 packet without subpacket 33, got %d (fpr=%x)", len(pkts), pkts[0].fpr)
	}

	newPinned := func(pinnedFP string) *Verifier {
		t.Helper()
		v, err := NewVerifier(VerifierConfig{
			Keyring: keyring,
			Pins: []SignerPin{{
				HostRegex:    regexp.MustCompile(`^archive\.example\.com$`),
				Fingerprints: map[string]struct{}{pinnedFP: {}},
			}},
			RequireSignature: true,
			RequirePinned:    true,
			AllowShortKeyID:  true,
			Logger:           silentLogger(),
		})
		if err != nil {
			t.Fatalf("NewVerifier: %v", err)
		}
		return v
	}

	cases := []struct {
		name       string
		pinnedFP   string
		signerPriv *packet.PrivateKey
		includeFPR bool
		wantErr    error
	}{
		{
			name:       "pinned sub1 accepts sub1 with subpacket 33",
			pinnedFP:   upperFP(sub1.PublicKey.Fingerprint),
			signerPriv: sub1.PrivateKey,
			includeFPR: true,
		},
		{
			name:       "pinned sub1 accepts sub1 without subpacket 33",
			pinnedFP:   upperFP(sub1.PublicKey.Fingerprint),
			signerPriv: sub1.PrivateKey,
			includeFPR: false,
		},
		{
			name:       "pinned sub1 rejects unpinned sibling sub2 with subpacket 33",
			pinnedFP:   upperFP(sub1.PublicKey.Fingerprint),
			signerPriv: sub2.PrivateKey,
			includeFPR: true,
			wantErr:    ErrUntrustedSigner,
		},
		{
			name:       "pinned sub1 rejects unpinned sibling sub2 without subpacket 33",
			pinnedFP:   upperFP(sub1.PublicKey.Fingerprint),
			signerPriv: sub2.PrivateKey,
			includeFPR: false,
			wantErr:    ErrUntrustedSigner,
		},
		{
			name:       "pinned sub1 rejects unpinned primary with subpacket 33",
			pinnedFP:   upperFP(sub1.PublicKey.Fingerprint),
			signerPriv: e.PrivateKey,
			includeFPR: true,
			wantErr:    ErrUntrustedSigner,
		},
		{
			name:       "pinned sub1 rejects unpinned primary without subpacket 33",
			pinnedFP:   upperFP(sub1.PublicKey.Fingerprint),
			signerPriv: e.PrivateKey,
			includeFPR: false,
			wantErr:    ErrUntrustedSigner,
		},
		{
			name:       "pinned primary accepts primary without subpacket 33",
			pinnedFP:   upperFP(e.PrimaryKey.Fingerprint),
			signerPriv: e.PrivateKey,
			includeFPR: false,
		},
		{
			name:       "pinned primary rejects unpinned sub1 without subpacket 33",
			pinnedFP:   upperFP(e.PrimaryKey.Fingerprint),
			signerPriv: sub1.PrivateKey,
			includeFPR: false,
			wantErr:    ErrUntrustedSigner,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := newPinned(tc.pinnedFP)

			inlineBody := clearsignWithKey(t, tc.signerPriv, tc.includeFPR, release)
			plain, err := v.VerifyInline(context.Background(), newSuite(), inlineBody)
			switch {
			case tc.wantErr == nil && err != nil:
				t.Errorf("VerifyInline: unexpected error: %v", err)
			case tc.wantErr == nil && !bytes.Equal(plain, release):
				t.Errorf("VerifyInline: plaintext mismatch")
			case tc.wantErr != nil && !errors.Is(err, tc.wantErr):
				t.Errorf("VerifyInline: err = %v, want errors.Is %v", err, tc.wantErr)
			}

			detachedSig := detachSignWithKey(t, tc.signerPriv, tc.includeFPR, release)
			got, err := v.VerifyDetached(context.Background(), newSuite(), release, detachedSig)
			switch {
			case tc.wantErr == nil && err != nil:
				t.Errorf("VerifyDetached: unexpected error: %v", err)
			case tc.wantErr == nil && !bytes.Equal(got, release):
				t.Errorf("VerifyDetached: release mismatch")
			case tc.wantErr != nil && !errors.Is(err, tc.wantErr):
				t.Errorf("VerifyDetached: err = %v, want errors.Is %v", err, tc.wantErr)
			}
		})
	}
}

// TestVerifier_ShortKeyID_IntraEntityCollision checks both halves of
// intra-entity 8-byte key-ID collisions on the short-keyid fallback path:
//  1. When both keys on the entity are in trustFPs (broad trust), lookup
//     must fail closed with ErrAmbiguousKeyID rather than guessing.
//  2. When a pin restricts trustFPs to only one of the colliding keys
//     (sub1), short-keyid verification must accept sub1's signature and
//     reject a signature made by the unpinned colliding primary key.
func TestVerifier_ShortKeyID_IntraEntityCollision(t *testing.T) {
	e := policyKey(t, "IntraCollide", cfgEd25519)
	withSigningSubkey(t, e, cfgEd25519)
	sub1 := e.Subkeys[len(e.Subkeys)-1]
	// Patch the primary key's 8-byte KeyId to collide with sub1's while
	// keeping their 20-byte fingerprints distinct.
	e.PrimaryKey.KeyId = sub1.PublicKey.KeyId
	e.PrivateKey.PublicKey.KeyId = sub1.PublicKey.KeyId

	keyring := keyringFromEntities([]*openpgp.Entity{e}, nil)
	release := []byte(fakeReleasePlaintext)

	sub1Short := clearsignWithKey(t, sub1.PrivateKey, false, release)
	primShort := clearsignWithKey(t, e.PrivateKey, false, release)

	// Broad trust: both primary and sub1 are in trustFPs -> ErrAmbiguousKeyID.
	broad, err := NewVerifier(VerifierConfig{
		Keyring:          keyring,
		RequireSignature: true,
		AllowShortKeyID:  true,
		Logger:           silentLogger(),
	})
	if err != nil {
		t.Fatalf("NewVerifier(broad): %v", err)
	}
	for name, body := range map[string][]byte{"sub1": sub1Short, "primary": primShort} {
		if _, err := broad.VerifyInline(context.Background(), newSuite(), body); !errors.Is(err, ErrAmbiguousKeyID) {
			t.Errorf("broad trust, short-keyid sig by %s: err = %v, want ErrAmbiguousKeyID", name, err)
		}
	}

	// Pinned to sub1 alone: sub1's short-keyid sig succeeds; unpinned
	// colliding primary's short-keyid sig must fail verification because
	// S2 binds verification strictly to sub1.
	pinned, err := NewVerifier(VerifierConfig{
		Keyring: keyring,
		Pins: []SignerPin{{
			HostRegex:    regexp.MustCompile(`^archive\.example\.com$`),
			Fingerprints: map[string]struct{}{upperFP(sub1.PublicKey.Fingerprint): {}},
		}},
		RequireSignature: true,
		RequirePinned:    true,
		AllowShortKeyID:  true,
		Logger:           silentLogger(),
	})
	if err != nil {
		t.Fatalf("NewVerifier(pinned): %v", err)
	}
	if _, err := pinned.VerifyInline(context.Background(), newSuite(), sub1Short); err != nil {
		t.Fatalf("pinned sub1, short-keyid sig by sub1: %v; want accepted", err)
	}
	if _, err := pinned.VerifyInline(context.Background(), newSuite(), primShort); err == nil {
		t.Fatalf("pinned sub1, short-keyid sig by colliding unpinned primary: accepted; want rejected")
	}
}

// TestVerifier_IssuerFingerprint_BoundStrictlyToExactKey pins that S2's
// p.fpr != nil path resolves the exact (entity, publicKey) matching the
// 20-byte issuerFP and verifies + computes signerStrength strictly against
// that key:
//   - A colliding uncountable/revoked key loaded ahead of the trusted key
//     cannot forge a signature stamping the trusted key's fingerprint.
//   - An unpinned primary key on a pinned entity sharing a key ID with the
//     pinned subkey cannot forge a signature stamping the subkey's fingerprint.
//   - Conversely, a genuine signature from the trusted key succeeds even when
//     a colliding key precedes it in trustSet (eliminating the HD-10 quirk).
//   - signerStrength is evaluated against the exact verified key, not a
//     weak colliding sibling subkey on the same entity.
func TestVerifier_IssuerFingerprint_BoundStrictlyToExactKey(t *testing.T) {
	release := []byte(fakeReleasePlaintext)

	t.Run("cross-entity uncountable collider cannot spoof trusted fingerprint", func(t *testing.T) {
		collider := policyKey(t, "Collider", cfgEd25519)
		trusted := policyKey(t, "Trusted", cfgEd25519)
		collider.PrimaryKey.KeyId = trusted.PrimaryKey.KeyId
		collider.PrivateKey.PublicKey.KeyId = trusted.PrimaryKey.KeyId

		colliderFP := upperFP(collider.PrimaryKey.Fingerprint)
		trustedFP := upperFP(trusted.PrimaryKey.Fingerprint)

		// Load collider BEFORE trusted in trustSet and mark collider uncountable.
		keyring := keyringFromEntities(
			[]*openpgp.Entity{collider, trusted},
			map[string]keyMarks{
				colliderFP: {{why: pgperrors.ErrKeyRevoked}},
			},
		)
		v, err := NewVerifier(VerifierConfig{
			Keyring:          keyring,
			RequireSignature: true,
			Logger:           silentLogger(),
		})
		if err != nil {
			t.Fatalf("NewVerifier: %v", err)
		}

		// Collider signs while stamping trusted's 20-byte IssuerFingerprint
		// and shared 8-byte IssuerKeyId.
		forgedInline := clearsignSpoofingIssuer(t, collider.PrivateKey, trusted.PrimaryKey.Fingerprint, trusted.PrimaryKey.KeyId, release)
		forgedDetached := detachSignSpoofingIssuer(t, collider.PrivateKey, trusted.PrimaryKey.Fingerprint, trusted.PrimaryKey.KeyId, release)

		// Premise: layer P parses the packet with issuerFP == trustedFP, and
		// go-crypto over the whole trustSet verifies it using collider.
		m, pkts := inlineParts(t, forgedInline)
		if len(pkts) != 1 || upperFP(pkts[0].fpr) != trustedFP {
			t.Fatalf("test premise: parsed fpr = %q, want %q", upperFP(pkts[0].fpr), trustedFP)
		}
		if _, signer, err := openpgp.VerifyDetachedSignature(keyring.EntityList(), bytes.NewReader(m), bytes.NewReader(pkts[0].raw), nil); err != nil || signer != collider {
			t.Fatalf("test premise: whole-trustSet verify gave signer=%v err=%v; want collider with nil err", signer, err)
		}

		if _, err := v.VerifyInline(context.Background(), newSuite(), forgedInline); err == nil {
			t.Fatalf("VerifyInline: forged sig by uncountable collider stamping trusted FP was accepted; want rejected")
		} else if got := ClassifyVerifyErr(err); got != "crypto_verify_failed" {
			t.Errorf("VerifyInline: reason = %q (err=%v), want crypto_verify_failed", got, err)
		}
		if _, err := v.VerifyDetached(context.Background(), newSuite(), release, forgedDetached); err == nil {
			t.Fatalf("VerifyDetached: forged sig by uncountable collider stamping trusted FP was accepted; want rejected")
		}
	})

	t.Run("intra-entity unpinned colliding primary cannot spoof pinned subkey fingerprint", func(t *testing.T) {
		e := policyKey(t, "Entity", cfgEd25519)
		withSigningSubkey(t, e, cfgEd25519)
		sub := e.Subkeys[len(e.Subkeys)-1]
		// Primary precedes subkey in EntityList.KeysByIdUsage; patch KeyId to collide.
		e.PrimaryKey.KeyId = sub.PublicKey.KeyId
		e.PrivateKey.PublicKey.KeyId = sub.PublicKey.KeyId

		keyring := keyringFromEntities([]*openpgp.Entity{e}, nil)
		v, err := NewVerifier(VerifierConfig{
			Keyring: keyring,
			Pins: []SignerPin{{
				HostRegex:    regexp.MustCompile(`^archive\.example\.com$`),
				Fingerprints: map[string]struct{}{upperFP(sub.PublicKey.Fingerprint): {}},
			}},
			RequireSignature: true,
			RequirePinned:    true,
			Logger:           silentLogger(),
		})
		if err != nil {
			t.Fatalf("NewVerifier: %v", err)
		}

		forgedInline := clearsignSpoofingIssuer(t, e.PrivateKey, sub.PublicKey.Fingerprint, sub.PublicKey.KeyId, release)
		forgedDetached := detachSignSpoofingIssuer(t, e.PrivateKey, sub.PublicKey.Fingerprint, sub.PublicKey.KeyId, release)

		// Premise: go-crypto against EntityList{e} verifies it with unpinned primary.
		m, pkts := inlineParts(t, forgedInline)
		if _, _, err := openpgp.VerifyDetachedSignature(openpgp.EntityList{e}, bytes.NewReader(m), bytes.NewReader(pkts[0].raw), nil); err != nil {
			t.Fatalf("test premise: EntityList{e} verify err = %v; want nil (verifies via colliding primary)", err)
		}

		if _, err := v.VerifyInline(context.Background(), newSuite(), forgedInline); err == nil {
			t.Fatalf("VerifyInline: unpinned colliding primary stamping pinned subkey FP was accepted; want rejected")
		}
		if _, err := v.VerifyDetached(context.Background(), newSuite(), release, forgedDetached); err == nil {
			t.Fatalf("VerifyDetached: unpinned colliding primary stamping pinned subkey FP was accepted; want rejected")
		}
	})

	t.Run("valid signature verifies when colliding key precedes signer in trustSet (HD-10)", func(t *testing.T) {
		collider := policyKey(t, "Collider", cfgEd25519)
		signer := policyKey(t, "Signer", cfgEd25519)
		collider.PrimaryKey.KeyId = signer.PrimaryKey.KeyId
		collider.PrivateKey.PublicKey.KeyId = signer.PrimaryKey.KeyId

		keyring := keyringFromEntities([]*openpgp.Entity{collider, signer}, nil)
		v, err := NewVerifier(VerifierConfig{
			Keyring:          keyring,
			RequireSignature: true,
			Logger:           silentLogger(),
		})
		if err != nil {
			t.Fatalf("NewVerifier: %v", err)
		}

		inlineBody := clearsignWith(t, signer, release)
		detachedSig := detachSignWith(t, signer, release, true)
		wantFP := upperFP(signer.PrimaryKey.Fingerprint)

		// Premise: go-crypto over the whole trustSet fails the valid signature.
		m, pkts := inlineParts(t, inlineBody)
		if got, _, err := openpgp.VerifyDetachedSignature(keyring.EntityList(), bytes.NewReader(m), bytes.NewReader(pkts[0].raw), nil); got != nil || err == nil {
			t.Fatalf("test premise: whole-trustSet verify gave sig=%v err=%v; want failure", got != nil, err)
		}

		plain, signers, err := v.VerifyInlineSigners(context.Background(), newSuite(), inlineBody)
		if err != nil {
			t.Fatalf("VerifyInlineSigners: %v; want accepted", err)
		}
		if !bytes.Equal(plain, release) {
			t.Fatalf("VerifyInlineSigners: plaintext mismatch")
		}
		if signers.Strong != wantFP {
			t.Errorf("VerifyInlineSigners: Strong = %q, want %q", signers.Strong, wantFP)
		}

		got, detSigners, err := v.VerifyDetachedSigners(context.Background(), newSuite(), release, detachedSig)
		if err != nil {
			t.Fatalf("VerifyDetachedSigners: %v; want accepted", err)
		}
		if !bytes.Equal(got, release) {
			t.Fatalf("VerifyDetachedSigners: release mismatch")
		}
		if detSigners.Strong != wantFP {
			t.Errorf("VerifyDetachedSigners: Strong = %q, want %q", detSigners.Strong, wantFP)
		}
	})

	t.Run("signerStrength reads exact verified subkey despite colliding weak sibling", func(t *testing.T) {
		e := policyKey(t, "PrimaryStrong", cfgEd25519)
		withSigningSubkey(t, e, cfgRSA1024)
		weakSub := &e.Subkeys[len(e.Subkeys)-1]
		withSigningSubkey(t, e, cfgEd25519)
		strongSub := &e.Subkeys[len(e.Subkeys)-1]
		// Weak subkey precedes strong subkey and shares its 8-byte KeyId.
		weakSub.PublicKey.KeyId = strongSub.PublicKey.KeyId
		weakSub.PrivateKey.PublicKey.KeyId = strongSub.PublicKey.KeyId

		keyring := keyringFromEntities([]*openpgp.Entity{e}, nil)
		v, err := NewVerifier(VerifierConfig{
			Keyring:          keyring,
			RequireSignature: true,
			Logger:           silentLogger(),
		})
		if err != nil {
			t.Fatalf("NewVerifier: %v", err)
		}
		v.now = func() time.Time { return time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC) }

		body := clearsignWithConfig(t, &openpgp.Entity{PrivateKey: strongSub.PrivateKey}, release, &packet.Config{
			DefaultHash: crypto.SHA256,
			Time:        func() time.Time { return time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC) },
		})
		_, signers, err := v.VerifyInlineSigners(context.Background(), newSuite(), body)
		if err != nil {
			t.Fatalf("VerifyInlineSigners: %v; want accepted", err)
		}
		wantFP := upperFP(strongSub.PublicKey.Fingerprint)
		if signers.Strong != wantFP {
			t.Errorf("Strong = %q (counted=%v), want %q", signers.Strong, signers.Counted, wantFP)
		}
	})
}

// TestVerifier_PinnedFingerprintAbsentFromKeyringCannotBeSpoofed pins that
// when a [[trusted_signer]] block lists both an installed key (present) and
// uninstalled fingerprints (collidingAbsentFP, absentOther), a signature
// naming an uninstalled fingerprint — even when forged by present whose
// 8-byte key ID matches collidingAbsentFP — is rejected with
// ErrUntrustedSigner rather than verifying against present.
func TestVerifier_PinnedFingerprintAbsentFromKeyringCannotBeSpoofed(t *testing.T) {
	present := policyKey(t, "Present", cfgEd25519)
	absentOther := policyKey(t, "AbsentOther", cfgEd25519)

	// Construct a distinct 20-byte fingerprint not present in the keyring
	// that shares present's 8-byte key ID (last 8 bytes).
	collidingAbsentFP := append([]byte(nil), present.PrimaryKey.Fingerprint...)
	collidingAbsentFP[0] ^= 0xff

	// Keyring holds only present; pin lists present and both absent keys.
	keyring := keyringFromEntities([]*openpgp.Entity{present}, nil)
	v, err := NewVerifier(VerifierConfig{
		Keyring: keyring,
		Pins: []SignerPin{{
			HostRegex: regexp.MustCompile(`^archive\.example\.com$`),
			Fingerprints: map[string]struct{}{
				upperFP(present.PrimaryKey.Fingerprint):     {},
				upperFP(collidingAbsentFP):                  {},
				upperFP(absentOther.PrimaryKey.Fingerprint): {},
			},
		}},
		RequireSignature: true,
		RequirePinned:    true,
		Logger:           silentLogger(),
	})
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}

	release := []byte(fakeReleasePlaintext)
	// Forged signature by present claiming collidingAbsentFP passes P4 and S1
	// (present is in the host keyring) but must be rejected by S2.
	forged := clearsignSpoofingIssuer(t, present.PrivateKey, collidingAbsentFP, present.PrimaryKey.KeyId, release)
	if _, err := v.VerifyInline(context.Background(), newSuite(), forged); !errors.Is(err, ErrUntrustedSigner) {
		t.Fatalf("forged sig claiming absent pinned FP: err = %v, want ErrUntrustedSigner", err)
	}
	// Genuine signature by an uninstalled pinned key (non-colliding KeyID)
	// is skipped by S1 and rejected by S2 with ErrUntrustedSigner.
	byAbsent := clearsignWith(t, absentOther, release)
	if _, err := v.VerifyInline(context.Background(), newSuite(), byAbsent); !errors.Is(err, ErrUntrustedSigner) {
		t.Fatalf("sig by absent pinned key: err = %v, want ErrUntrustedSigner", err)
	}
	// Sanity: genuine signature by present itself still verifies.
	byPresent := clearsignWith(t, present, release)
	if _, err := v.VerifyInline(context.Background(), newSuite(), byPresent); err != nil {
		t.Fatalf("sig by installed pinned key: %v; want accepted", err)
	}
}
