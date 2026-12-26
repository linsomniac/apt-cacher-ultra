package gpg

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	pgperrors "github.com/ProtonMail/go-crypto/openpgp/errors"
	"github.com/ProtonMail/go-crypto/openpgp/packet"

	"github.com/linsomniac/apt-cacher-ultra/internal/apttext"
	"github.com/linsomniac/apt-cacher-ultra/internal/freshness"
	"github.com/linsomniac/apt-cacher-ultra/internal/observability"
)

// SignerPin is a parsed [[trusted_signer]] block. The HostRegex is
// pre-compiled at construction; the Fingerprints set is uppercase
// 40-char hex.
type SignerPin struct {
	HostRegex    *regexp.Regexp
	Fingerprints map[string]struct{}
}

// VerifierConfig bundles dependencies for NewVerifier.
type VerifierConfig struct {
	Keyring *Keyring
	Pins    []SignerPin
	// RequireSignature no longer affects verification (spec C5 rev 4); cmd
	// uses adoption.require_signature only for its empty-keyring startup gate.
	RequireSignature bool
	RequirePinned    bool

	// AllowShortKeyID controls the SPEC2 §7.6.3 fallback for signatures
	// that omit the IssuerFingerprint subpacket (subpacket 33) and
	// carry only the legacy 8-byte issuer keyid (subpacket 16). When
	// true (the default), the verifier looks up the keyid in the
	// per-suite trust set and, on unique match, verifies against that
	// entity — matching apt's own broad behavior. When false, signatures
	// without IssuerFingerprint are rejected with ErrShortKeyID
	// regardless of whether the keyid would match. The fallback
	// emits one INFO log per (host, suite_path) per process (and again
	// once its set has started over past onceSetMax suites) the first
	// time it accepts a signature, so operators can inventory
	// which repos rely on the legacy form.
	//
	// Real-world third-party signers (notably Docker, Microsoft) still
	// emit signatures without subpacket 33; default-true preserves
	// snapshot adoption for those repos while operators that prefer
	// the stricter policy set the toggle false.
	AllowShortKeyID bool

	// AcceptAnySigner relaxes the trust + cryptographic checks for
	// unpinned suites (SPEC2 §7.6.2 bypass branch). When true and no
	// [[trusted_signer]] block matches the suite, the verifier parses
	// the anchor structurally — the text, armor and packet layers (the
	// hardening plan's DN-11: T, A, P), as on every path — and returns
	// the signed text (or Release bytes verbatim in detached mode)
	// without consulting the host keyring. Pinned suites are
	// unaffected — the matched fingerprints remain authoritative and
	// the full trust + crypto path runs as before.
	//
	// This is the SPEC2 §5.1 adoption.accept_any_signer toggle. The
	// security argument is that the proxy stores and serves the
	// original signed bytes; apt clients on the fleet remain the
	// authoritative trust anchor via their own per-source Signed-By
	// rules.
	AcceptAnySigner bool

	Logger *slog.Logger
}

// Verifier implements freshness.Verifier using the host apt keyring
// narrowed per-suite by SPEC2 §7.6.2 trust-set rules. One Verifier
// instance is shared across all suites.
type Verifier struct {
	keyring         *Keyring
	pins            []SignerPin
	requirePinned   bool
	allowShortKeyID bool
	acceptAnySigner bool
	logger          *slog.Logger

	// shortKeyIDLogged tracks suites for which a short-keyid-fallback
	// acceptance has already been logged this process. Keyed by
	// "canonical_host|suite_path"; at most onceSetMax keys, then it starts
	// over (spec C9).
	shortKeyIDLogged onceSet

	// untrustedSignerLogged tracks suites for which an
	// adoption_untrusted_signer rejection has already been logged since
	// the set last started over (at most onceSetMax keys, as
	// shortKeyIDLogged). Same dedupe shape as shortKeyIDLogged so the log
	// surface is a finite inventory of "which (host, suite) pairs need new
	// keys" rather than a per-tick noise stream.
	untrustedSignerLogged onceSet

	// unverifiedSignerLogged tracks suites for which an
	// adoption_unverified_signer acceptance has already been logged since
	// the set last started over (at most onceSetMax keys). Fires under
	// accept_any_signer when the bypass branch runs. Same dedupe shape as
	// the other once-loggers.
	unverifiedSignerLogged onceSet

	// now, when set, is the time S2 checks signatures at (go-crypto's
	// expiry and revocation checks: sigConfig); nil, as NewVerifier leaves
	// it, is the wall clock. A test's clock: real vendors' keys expire
	// (vendors_test.go, the re-review's V-RM3).
	now func() time.Time
}

// Compile-time interface check: Verifier satisfies freshness.Verifier.
var _ freshness.Verifier = (*Verifier)(nil)

// Compile-time interface check: Verifier reports the signers the adopter's
// signer downgrade guard reads (Task 9d); without it the guard stands down.
var _ freshness.SignerVerifier = (*Verifier)(nil)

// NewVerifier validates dependencies and constructs a Verifier.
func NewVerifier(cfg VerifierConfig) (*Verifier, error) {
	if cfg.Keyring == nil {
		return nil, errors.New("gpg: nil Keyring")
	}
	for i, p := range cfg.Pins {
		if p.HostRegex == nil {
			return nil, fmt.Errorf("gpg: pins[%d] has nil HostRegex", i)
		}
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Verifier{
		keyring:         cfg.Keyring,
		pins:            cfg.Pins,
		requirePinned:   cfg.RequirePinned,
		allowShortKeyID: cfg.AllowShortKeyID,
		acceptAnySigner: cfg.AcceptAnySigner,
		logger:          logger,
	}, nil
}

// ClassifyVerifyErr maps an error returned from VerifyInline /
// VerifyDetached (possibly wrapped by the adopter) to the SPEC5 §10.5
// `recent_adoptions[].reason` short tag. Returns "" when err is nil.
// Unknown errors that chain through ErrAdoptionGPGFailed without a
// recognized gpg sentinel return "crypto_verify_failed": since the hybrid
// verifier (layers T, A and P refuse with the malformed_* sentinels, S1
// with ErrBadSignature) that is S2 finding a trusted packet it does not
// count — its key or signature expired or revoked (go-crypto's error), its
// key marked by the keyring (uncountableKey), its key unable to sign, a
// SHA-1 hash, apt's erasure or a packet sqv does not read (discount) — and
// the empty-input errors of VerifyDetachedSigners (docs/open-decisions.md,
// *Open*: "What crypto_verify_failed still means"; the final review's D-M6).
//
// freshness imports observability and depends on this function through
// an injected classifier so this gpg package remains the single owner
// of the gpg-sentinel → reason mapping.
func ClassifyVerifyErr(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, ErrUnpinnedSuite):
		return "unpinned_suite"
	case errors.Is(err, ErrMalformedClearsign):
		return "malformed_clearsign"
	case errors.Is(err, ErrMalformedSignature):
		return "malformed_signature"
	case errors.Is(err, ErrMissingSignature):
		return "missing_signature"
	case errors.Is(err, ErrShortKeyID):
		return "short_keyid"
	case errors.Is(err, ErrUntrustedSigner):
		return "untrusted_signer"
	case errors.Is(err, ErrAmbiguousKeyID):
		return "ambiguous_keyid"
	case errors.Is(err, ErrNoUsableSignature):
		return "no_usable_signature"
	case errors.Is(err, ErrBadSignature):
		return "bad_signature"
	}
	return "crypto_verify_failed"
}

// Sentinel errors returned by VerifyInline. Callers (the Adopter) wrap
// these into ErrAdoptionGPGFailed for the SPEC2 §10.2 categorized log.
var (
	// ErrUnpinnedSuite means RequirePinned is true and no
	// [[trusted_signer]] block matched the suite's canonical host.
	ErrUnpinnedSuite = errors.New("adoption_unpinned_suite")

	// ErrMissingSignature means the InRelease body carries no clearsign
	// marker at all. Since spec C5 rev 4 this is an error whatever
	// adoption.require_signature says: unsigned metadata is adopted only
	// through the explicit unsigned form (phase E), never as inline.
	ErrMissingSignature = errors.New("InRelease is not clearsigned")

	// ErrMalformedClearsign means the body carries the clearsign marker
	// but is not a clearsigned message in the shape the cache accepts
	// (the hardening plan's DN-11): apt's own text layer refuses it (T1–T4,
	// internal/apttext: the marker not on line 1, a line after the END line,
	// an undashed "-" line), or the cache's text rules do (T5, T6, F0, one
	// armor block), or its armor or packets fall outside the canonical
	// grammar (A1–A6, armor_canon.go: a forged checksum, a damaged armor;
	// P1–P5, sigpacket.go: packets apt refuses or that some apt parses
	// otherwise). Its detail names the layer and the rule. It is never
	// treated as text.
	ErrMalformedClearsign = errors.New("InRelease clearsign envelope is malformed")

	// ErrMalformedSignature means a Release.gpg is not one ASCII-armored
	// signature block in the shape the cache accepts (DN-11's T, A and P
	// for the detached form: bytes before its BEGIN line — a binary
	// signature included — or after its END line, a damaged armor, a
	// forged armor checksum, packets apt refuses or that some apt parses
	// otherwise). The detached twin of ErrMalformedClearsign. Its text
	// starts with the file's name, capital R and all (the hardening plan's
	// DN-4), hence the ST1005 exemption. It claims nothing of apt: it heads
	// every detached refusal, the strict deviations every apt accepts
	// included (Task 9c's fix round, ruling R-9c-1; it read "… block apt
	// accepts" until then; TestMalformedSentinels_ClaimNoAptVerdict).
	ErrMalformedSignature = errors.New("Release.gpg is not one ASCII-armored signature block in the shape the cache accepts") //nolint:staticcheck // ST1005: starts with the file name Release.gpg

	// ErrShortKeyID means the signature lacks the long-form
	// IssuerFingerprint subpacket. SPEC2 §7.6.3 rejects short-keyid-
	// only signatures.
	ErrShortKeyID = errors.New("signature lacks IssuerFingerprint subpacket (long-form fingerprint required)")

	// ErrUntrustedSigner means the signature's IssuerFingerprint is
	// not in the per-suite trust set.
	ErrUntrustedSigner = errors.New("signing key not in trust set")

	// ErrNoUsableSignature means none of the signatures in the
	// clearsigned block had a valid IssuerFingerprint within the
	// trust set.
	ErrNoUsableSignature = errors.New("no signature with trusted IssuerFingerprint")

	// ErrAmbiguousKeyID means the short-keyid fallback found more
	// than one key in the per-suite trust set with the same 8-byte
	// keyid. Acceptance on the first match would let a colliding
	// key (an "Evil 32"-style adversarial fingerprint, or a
	// legitimate but redundant operator-staged duplicate) silently
	// substitute for the intended signer. Fail closed.
	ErrAmbiguousKeyID = errors.New("ambiguous short issuer keyid in trust set")

	// ErrBadSignature means a signature packet whose issuer names a key
	// in the host keyring (whatever its usage: Task 9e's fix round) failed
	// its cryptographic check against every key of that ID, or verified with a
	// SignatureError (S1, requireKnownSignaturesVerify): gpgv's BADSIG,
	// which makes apt refuse the anchor even beside a good signature (the
	// 2026-09 security review's VC-1).
	ErrBadSignature = errors.New("a signature from a known key failed verification")
)

// VerifyInline implements freshness.Verifier. It returns M, the signed
// text as apt's own splitter reads it (layer T), which is what the
// client's apt hands its verifier and then its Release parser.
//
// Order of checks (each fails closed), the hardening plan's DN-11:
//  0. Resolve the per-suite trust set (resolveTrustSet); if RequirePinned
//     and no pin matches, abort (ErrUnpinnedSuite), whatever the anchor's
//     shape (the re-review's V-RM1).
//  1. T (internal/apttext): apt's SplitClearSignedFile, ported, and the
//     cache's text rules: M and the one armor block. A body no line of
//     which is the clearsign marker is ErrMissingSignature; any other
//     refusal is ErrMalformedClearsign, in every mode (the "verified
//     bytes == stored bytes" rule of SPEC2 §7.5 step 2: nothing around
//     the clearsigned message, no line the cache would ignore and apt
//     would read).
//  2. A (armor_canon.go) and P (sigpacket.go): the armor, as a
//     canonical whitelist, and its signature packets, by the cache's own
//     v4 parser: ErrMalformedClearsign.
//  3. Under accept_any_signer with no pin matched (step 0), accept here
//     (SPEC2 §7.6.2's bypass: T, A and P passed, so at least one
//     signature packet).
//  4. S1 (requireKnownSignaturesVerify): every signature packet gpgv
//     checks whose issuer names a key in the host keyring verifies, as
//     apt's BADSIG refuses the anchor even beside a good signature:
//     ErrBadSignature. Not on the bypass path (the hardening plan's DN-8).
//  5. S2 (verifyAnyTrusted): one packet gpgv checks passes BOTH the
//     long-form-fingerprint trust check AND verifies cryptographically
//     against the trust set, and S2 counts it (discount: SHA-256, -384 or
//     -512, ruling HD-18; not erased by apt at a later SHA-1 packet by its
//     key). Without the coupling, a multi-sig block could satisfy
//     the policy with one packet (decoy) and verify a different packet
//     (the actual cryptographic anchor).
//
// AIDEV-NOTE: I-1 (the 2026-09 security review): go-crypto v1.4.1's
// clearsign.Decode panics (slice bounds [:-1]) on a signed text with no
// lines (fixed in v1.5.0). The verifier no longer calls it (nor
// armor.Decode, nor packet.Reader): go-crypto reads one packet at a time,
// only after layer P has validated its bytes. The freshness goroutines still recover, as
// defence in depth (TestVerifyInline_ZeroPlaintextIsAnErrorNotAPanic pins
// the empty signed text).
//
// ctx carries adoption log correlation. VerifyInline does no I/O —
// verification is CPU-bound and short.
func (v *Verifier) VerifyInline(ctx context.Context, suite freshness.SuiteRef, inRelease []byte) ([]byte, error) {
	m, _, err := v.VerifyInlineSigners(ctx, suite, inRelease)
	return m, err
}

// VerifyInlineSigners implements freshness.SignerVerifier: VerifyInline,
// and the anchor's signers (checkSignatures) for the signer downgrade
// guard (Task 9d).
func (v *Verifier) VerifyInlineSigners(ctx context.Context, suite freshness.SuiteRef, inRelease []byte) ([]byte, freshness.Signers, error) {
	var none freshness.Signers

	// Step 0: the suite's trust set; an unpinned suite under
	// require_pinned_signer is refused here, whatever the anchor.
	trust, err := v.resolveTrustSet(ctx, suite)
	if err != nil {
		return nil, none, err
	}

	// Step 1: layer T. Only a clearsigned envelope is inline metadata,
	// whatever require_signature says (spec C5 rev 4).
	//
	// AIDEV-NOTE: plan review finding 4. The old require_signature=false
	// branch returned the raw body here, which let a plain-text or
	// undecodable "InRelease" become a trust-bearing inline snapshot.
	// Never reintroduce a text fallback: unsigned repositories go through
	// the explicit unsigned form, which never vouches.
	cs, err := apttext.Inline(inRelease)
	if errors.Is(err, apttext.ErrNotClearsigned) {
		// apt reads such a body as not clearsigned. One that holds the
		// marker elsewhere — after a leading blank, space, tab or BOM
		// (ruling R-D2) — is reported as a damaged envelope, as before
		// the port: what the operator should hear about it.
		if bytes.Contains(inRelease, []byte(apttext.ClearsignBeginMarker)) {
			return nil, none, fmt.Errorf("%w: %w", ErrMalformedClearsign,
				refuse("T1", "line 1 is not %q, which the body holds elsewhere (apt reads it as not clearsigned)", apttext.ClearsignBeginMarker))
		}
		return nil, none, ErrMissingSignature
	}
	if err != nil {
		return nil, none, fmt.Errorf("%w: %w", ErrMalformedClearsign, err)
	}

	// Step 2: layers A and P.
	pkts, err := armorPackets(cs.Armor, cs.ArmorLine)
	if err != nil {
		return nil, none, fmt.Errorf("%w: %w", ErrMalformedClearsign, err)
	}

	// Steps 3-5.
	signers, err := v.checkSignatures(ctx, suite, trust, cs.Message, pkts)
	if err != nil {
		return nil, none, err
	}
	return cs.Message, signers, nil
}

// VerifyDetached verifies a detached signature (Release.gpg bytes)
// against the given Release bytes. Returns releaseBytes verbatim on
// success — there is no "extracted plaintext" the way clearsign has;
// the Release file IS the verified plaintext.
//
// sigBytes must be one ASCII-armored signature block, as apt-ftparchive's
// recommended workflow emits it (`gpg --detach-sign --armor`), in the
// shape the cache accepts (the hardening plan's DN-11): apt's own check of
// the file (layer T: its first line the BEGIN line, no line outside the
// armor; a binary Release.gpg is refused, as apt 2.2 to 3.2 refuse it,
// "unsupported binary format"), one armor block, the canonical armor (A)
// and v4 signature packets (P). Each refusal is ErrMalformedSignature.
//
// Order of checks (each fails closed):
//  1. Empty inputs are a programming error in the caller (the
//     freshness checker only routes here when both Release and
//     Release.gpg fetched non-empty bodies).
//  2. Resolve the per-suite trust set; if RequirePinned and no match,
//     abort, whatever the signature's shape (VerifyInline's step 0).
//  3. Layers T, A and P on sigBytes, on the bypass path too. Under
//     accept_any_signer with no pin matched, accept here.
//  4. S1 and S2 over the Release bytes, as VerifyInline's steps 4 and 5.
//
// As in VerifyInline, a missing signature never passes through: a
// detached path that arrived without Release.gpg never reaches this
// function (the freshness checker only switches to detached mode
// after fetching both bodies).
//
// AIDEV-NOTE: the detached form's "bare armor" guard (internal/apttext's
// history note): until the 2026-10-28 hardening plan it enforced none, and
// so adopted what apt refuses (VC-2, C-4) while every client of the suite
// then failed `apt update`. Enforced now by apt's own grammar, ported (T),
// before any parser reads the armor. Weak keys (the security review's C-3,
// its key half: RSA-1024 passes S2, as every gpgv 2.2 apt accepts it) stay
// accepted: crypto policy is not intersected across client generations
// (ruling HD-19); the signers this reports instead feed the adopter's
// signer downgrade guard (strength.go, Task 9d), which refuses an anchor
// that has lost its suite's strong signer. C-3's digest half is closed by
// S2's countability (ruling HD-18).
func (v *Verifier) VerifyDetached(ctx context.Context, suite freshness.SuiteRef, releaseBytes, sigBytes []byte) ([]byte, error) {
	m, _, err := v.VerifyDetachedSigners(ctx, suite, releaseBytes, sigBytes)
	return m, err
}

// VerifyDetachedSigners implements freshness.SignerVerifier:
// VerifyDetached, and the anchor's signers (checkSignatures) for the
// signer downgrade guard (Task 9d).
func (v *Verifier) VerifyDetachedSigners(ctx context.Context, suite freshness.SuiteRef, releaseBytes, sigBytes []byte) ([]byte, freshness.Signers, error) {
	var none freshness.Signers

	if len(releaseBytes) == 0 {
		return nil, none, errors.New("empty Release body")
	}
	if len(sigBytes) == 0 {
		return nil, none, errors.New("empty Release.gpg body")
	}
	trust, err := v.resolveTrustSet(ctx, suite)
	if err != nil {
		return nil, none, err
	}
	lines, err := apttext.Detached(sigBytes)
	if err != nil {
		return nil, none, fmt.Errorf("%w: %w", ErrMalformedSignature, err)
	}
	pkts, err := armorPackets(lines, 1)
	if err != nil {
		return nil, none, fmt.Errorf("%w: %w", ErrMalformedSignature, err)
	}
	signers, err := v.checkSignatures(ctx, suite, trust, releaseBytes, pkts)
	if err != nil {
		return nil, none, err
	}
	return releaseBytes, signers, nil
}

// armorPackets is layers A and P: the armor block's lines (first is
// lines[0]'s line number in the file) to its signature packets.
func armorPackets(lines [][]byte, first int) ([]sigPacket, error) {
	b, err := parseArmor(lines, first)
	if err != nil {
		return nil, err
	}
	return parseSigPackets(b)
}

// checkSignatures is layer S over the packets layer P read, signed being
// what they sign (M inline, the Release detached), under the suite's
// trust set (resolveTrustSet): the bypass, or S1 and S2. It returns the
// signers S2 counted (verifyAnyTrusted); the bypass verifies no packet, so
// its anchor never has a strong signer and the downgrade guard never fires
// on it (ruling G1).
func (v *Verifier) checkSignatures(ctx context.Context, suite freshness.SuiteRef, trust suiteTrust, signed []byte, pkts []sigPacket) (freshness.Signers, error) {
	if trust.bypass {
		// SPEC2 §7.6.2 bypass: the anchor parsed structurally (T, A and
		// P, so at least one signature packet: parseSigPackets refuses
		// none); trust + crypto check skipped. The original signed bytes
		// are what callers will persist and serve to apt clients, so
		// per-source Signed-By rules on the fleet remain the
		// authoritative trust anchor.
		//
		// AIDEV-NOTE: S1 (requireKnownSignaturesVerify) is deliberately
		// not applied here, for either form: the bypass verifies no
		// signature, and S1 would be its only signature check (the
		// hardening plan's DN-8, recorded Open). Do not add it here
		// without that decision. The structural layers are the same
		// code on both paths (TestVerifier_BypassRefusesEveryMalformedRow).
		v.logUnverifiedSignerOnce(ctx, suite, pkts[0])
		return freshness.Signers{}, nil
	}
	if len(trust.entities) == 0 {
		// No key can verify the signed metadata — fail closed. Unpinned:
		// the host keyring is empty (require_signature = false admits
		// that at startup). Pinned: the keyring holds none of the
		// pinned fingerprints (we already passed the RequirePinned
		// gate, so this is "configured but un-loadable").
		if !trust.pinned {
			return freshness.Signers{}, fmt.Errorf("%w: the host keyring is empty — signed suites cannot adopt until keys are installed or adoption.accept_any_signer is set", ErrNoUsableSignature)
		}
		return freshness.Signers{}, fmt.Errorf("%w: pin matched but no key in host keyring satisfies it", ErrNoUsableSignature)
	}
	checked := anyGpgvChecks(pkts)
	if err := v.requireKnownSignaturesVerify(signed, checked); err != nil {
		return freshness.Signers{}, err
	}
	if every := everyGpgvChecks(checked); len(every) < len(checked) {
		if err := v.requireKnownSignerEveryGpgvChecks(signed, every); err != nil {
			return freshness.Signers{}, err
		}
	}
	signers, err := v.verifyAnyTrusted(ctx, suite, trust.entities, trust.fps, signed, checked)
	if err == nil && signers.Strong == "" {
		// The packets gpgv does not check (anyGpgvChecks: signature types
		// that differ) are not counted either; the guard's WARN names them.
		for _, p := range pkts[len(checked):] {
			issuer := fmt.Sprintf("keyid:%016X", p.issuer)
			if p.fpr != nil {
				issuer = "fpr:" + upperFP(p.fpr)
			}
			signers.Uncounted = append(signers.Uncounted, issuer+" (not checked: gpgv checks the first packet alone when their signature types differ)")
		}
	}
	return signers, err
}

// The packet sets layer S reads, named for what they model (the second
// final review's V2-M5): anyGpgvChecks is what some supported gpgv checks,
// so a bad one among them by a known key refuses (S1), and S2 counts from
// it; everyGpgvChecks is what every supported gpgv checks, so it must hold
// a signature by a known key (requireKnownSignerEveryGpgvChecks). A
// generation's own rule about which packets it reads goes in the second.

// anyGpgvChecks returns the packets gpgv checks: every one when they share
// one signature type, else the first only. gpgv hashes the data as the
// first packet's type says (text or binary) and, when another packet's
// type differs, warns "multiple signatures detected. Only the first will
// be checked." (gnupg 2.2.27 to 2.4.8, g10/mainproc.c, proc_tree's
// multiple_ok; gnupg 1.4 too, everyGpgvChecks).
//
// AIDEV-NOTE: Task 9b's ruling on n_i_unknown00_first (batch fx12): every
// gpgv-based apt refuses an unknown key's binary-mode packet before a good
// text-mode one, because gpgv then checks the unknown key's alone; DN-11's
// P2 accepts both types. Measured both ways round (batch fx14): when that
// first packet is a good one, every apt accepts whatever follows
// (n_i_good_then_unknown00, n_i_good_then_badA00, n_d_good_then_badA01:
// sqv checks every packet and tolerates a bad one beside a good one); when
// it is not, every gpgv-based apt refuses (n_d_unknown01_first,
// n_i_badA00_then_good, n_d_badA01_then_good). So S1 and S2 read exactly
// the packets gpgv checks, and a lone binary-mode packet in an InRelease
// (o2_binary_sig_in_clearsign, every apt) still counts.
func anyGpgvChecks(pkts []sigPacket) []sigPacket {
	for _, p := range pkts[1:] {
		if p.sigType != pkts[0].sigType {
			return pkts[:1]
		}
	}
	return pkts
}

// everyGpgvChecks returns, of checked (anyGpgvChecks' packets), those every
// supported gpgv checks: all of them when they share one hash algorithm,
// else the first only, which is all gpgv 1.4 checks then (gnupg 1.4's
// proc_tree clears multiple_ok on any differing digest: "WARNING: multiple
// signatures detected.  Only the first will be checked."), where gpgv 2.x
// checks every one (it clears it on a differing digest only with attached
// data).
func everyGpgvChecks(checked []sigPacket) []sigPacket {
	for _, p := range checked[1:] {
		if p.hashAlgo != checked[0].hashAlgo {
			return checked[:1]
		}
	}
	return checked
}

// requireKnownSignerEveryGpgvChecks refuses an anchor whose packets every
// gpgv checks (everyGpgvChecks) hold none by a key in the host keyring that
// is live for it (liveSigner: the packet good by that key, the key neither
// expired nor revoked at the verifier's clock, nor marked by the key reader):
// some supported gpgv then sees no good signature (NO_PUBKEY, EXPKEYSIG,
// REVKEYSIG) and its apt refuses the anchor. It runs only where
// everyGpgvChecks narrows the set (gpgv 1.4's first-only): where every gpgv
// checks every packet, S2's count implies it, and S2's reasons stand.
//
// AIDEV-NOTE: V2-C1 (the second final review's lens V2, Task 8's verifier
// fix; a format rule over every generation, HD-19). gpgv 1.4 (ubuntu:16.04,
// ubuntu:14.04) checks only the first packet when the packets' hashes
// differ, so an unknown key's packet of another hash put first, key-free,
// makes those two refuse ("NO_PUBKEY", apt's GPG error) an anchor every
// other image accepts: batch fx22's mh_unkBsha1_then_good,
// mh_unkB384_then_good, mh_unkB_good_unkB512 and mh_d_unkB512_then_good,
// and e2_unknownB_good_sha1A (refused before by S2, now first here). Measured
// the other way round, gpgv 1.4 accepts a good first packet by a known key,
// whatever follows and whatever the key's usage (x3i_sha1_plus_good,
// e8_sha224A_then_good, us_good_primary_then_good512,
// us_good_enc_then_good512, mh_good_then_unkB384, mh_d_good_then_unkB512:
// every image accepts), and refuses a bad one (S1 refuses it here:
// g5_bad512_then_good256, us_bad_primary_then_good512). So the rule asks
// for a live known key, not for a packet S2 counts: S2's crypto policy (no
// SHA-1) is not intersected.
//
// AIDEV-NOTE: V2-R1-M1 (lens V2's re-review 1; the controller's ruling: class
// R2 for those clients, fixed narrowly). A good first packet by a known key
// that is expired or revoked, before one of another hash, is refused by gpgv
// 1.4 (ubuntu:16.04, 14.04: "The following signatures were invalid:
// KEYEXPIRED", REVKEYSIG) and accepted by every other image: fx21's
// rx_expT_then_good512, rx_revR_then_good512 and their detached twins; the
// same key's packet second (rx_good512_then_expT) or of the same hash
// (rx_expT_then_good), and a live first key (rx_good_then_good512), every
// image accepts. Such a packet is not key-free: it needs the private half of
// an expired or revoked key the clients still hold (a vendor's retired key,
// or a compromised one revoked for that reason), so it is no edit any
// on-path party can make, but whoever holds such a key can. The key's state
// is go-crypto's at the verifier's clock (the signing path's
// checkMessageSignatureDetails; keyLive for a key that cannot sign) and the
// key reader's marks (Keyring.uncountableKey). Host keyring, as S1: the
// parity caveat of docs/open-decisions.md's "S1 covers only the keys the
// cache holds" applies. No surveyed anchor mixes hashes. The
// accept_any_signer bypass reads no S (DN-8).
func (v *Verifier) requireKnownSignerEveryGpgvChecks(signed []byte, every []sigPacket) error {
	keyring := v.keyring.EntityList()
	now := time.Now()
	if v.now != nil {
		now = v.now()
	}
	known := false
	for _, p := range every {
		keys := keyring.KeysById(p.issuer)
		known = known || len(keys) > 0
		for _, k := range keys {
			if v.liveSigner(k, signed, p, now) {
				return nil
			}
		}
	}
	if known {
		return fmt.Errorf("%w: packet %d, issuer %016X, is the only one gpgv 1.4 checks (the packets' hashes differ), and its key is expired, revoked or marked at the verifier's clock", ErrNoUsableSignature, every[0].n, every[0].issuer)
	}
	return fmt.Errorf("%w: packet %d, issuer %016X, is the only one gpgv 1.4 checks (the packets' hashes differ), and no key in the host keyring has its ID", ErrNoUsableSignature, every[0].n, every[0].issuer)
}

// liveSigner reports whether p is k's good signature over signed and k is
// live at now: a signing key by go-crypto's verification at now (no expiry,
// revocation or expired signature: checkMessageSignatureDetails), any other
// key by verifiesDirectly and keyLive; and, either way, unmarked by the key
// reader (Keyring.uncountableKey). What gpgv 1.4 needs for a GOODSIG.
func (v *Verifier) liveSigner(k openpgp.Key, signed []byte, p sigPacket, now time.Time) bool {
	if why := v.keyring.uncountableKey(upperFP(k.PublicKey.Fingerprint), now); why != nil {
		return false
	}
	ring := singleKeyRing{entity: k.Entity, pubKey: k.PublicKey}
	if len(ring.KeysByIdUsage(p.issuer, packet.KeyFlagSign)) > 0 {
		got, _, verr := openpgp.VerifyDetachedSignature(ring,
			bytes.NewReader(signed), bytes.NewReader(p.raw), &packet.Config{Time: func() time.Time { return now }})
		return got != nil && verr == nil
	}
	return verifiesDirectly(k.PublicKey, signed, p.raw) && keyLive(k, p.raw, now)
}

// keyLive reports whether k, a key that cannot sign (verifiesDirectly's), is
// live at now: neither its primary, its primary identity nor (a subkey)
// itself revoked, neither its primary nor itself expired (the key's
// lifetime in its self-signature or binding), and the packet raw not
// expired. That is part of what go-crypto's checkMessageSignatureDetails
// judges for a signing key, not all of it: it does not check whether the
// primary's self-signature, the subkey's binding or its back-signature has
// itself expired (SigExpired), which that function refuses (the final
// review 2's V2-CC-M1; unmeasured, vendor-only: docs/open-decisions.md,
// *Open*, "Key files and anchors the cache refuses where every apt accepts
// them").
func keyLive(k openpgp.Key, raw []byte, now time.Time) bool {
	e := k.Entity
	selfSig, identity := e.PrimarySelfSignature()
	sub := k.PublicKey != e.PrimaryKey
	switch {
	case e.Revoked(now), identity != nil && identity.Revoked(now), sub && k.Revoked(now):
		return false
	case selfSig != nil && e.PrimaryKey.KeyExpired(selfSig, now):
		return false
	case sub && k.SelfSignature != nil && k.PublicKey.KeyExpired(k.SelfSignature, now):
		return false
	}
	pkt, err := packet.Read(bytes.NewReader(raw))
	if err != nil {
		return false
	}
	sig, ok := pkt.(*packet.Signature)
	return ok && !sig.SigExpired(now)
}

// suiteTrust is a suite's trust set (resolveTrustSet).
type suiteTrust struct {
	entities openpgp.EntityList  // to verify against (nil under bypass)
	fps      map[string]struct{} // their uppercase fingerprints (nil under bypass)
	pinned   bool                // at least one [[trusted_signer]] block matched
	bypass   bool                // accept_any_signer and no pin matched
}

// resolveTrustSet implements SPEC2 §7.6.2. Returns:
//   - entities: the openpgp.EntityList to verify against (nil under bypass)
//   - fps:      the uppercase-fingerprint set (for IssuerFingerprint check;
//     nil under bypass)
//   - pinned:   true iff at least one [[trusted_signer]] block matched
//   - bypass:   true iff acceptAnySigner is on AND no pin matched — the
//     caller must skip the trust + cryptographic verification entirely
//     and accept the body after a structural decode. requirePinned is
//     evaluated first, so a require_pinned_signer + accept_any_signer
//     combination still fails-closed on unpinned suites (pins remain a
//     hard requirement; the relaxation only governs verification within
//     the broad-trust branch).
//   - err:      ErrUnpinnedSuite when RequirePinned and no pin matched
//
// AIDEV-NOTE: the verifier resolves it before layers T, A and P (the
// re-review's V-RM1): an unpinned suite under require_pinned_signer is a
// configuration fault, which the operator hears about (unpinned_suite,
// the rollout signal for integrity.require_pinned_signer, and the WARN
// below) whatever the anchor's shape; when Task 9b moved the layers
// first, a malformed anchor hid it. It decides nothing about the anchor:
// a pinned or unrequired suite's malformed anchor keeps its reason.
func (v *Verifier) resolveTrustSet(ctx context.Context, suite freshness.SuiteRef) (suiteTrust, error) {
	var matched []SignerPin
	for _, p := range v.pins {
		if p.HostRegex.MatchString(suite.CanonicalHost) {
			matched = append(matched, p)
		}
	}
	if len(matched) == 0 {
		if v.requirePinned {
			observability.AdoptionLogger(ctx, v.logger).Warn("adoption_unpinned_suite",
				"canonical_host", suite.CanonicalHost,
				"suite_path", suite.SuitePath,
			)
			// Multi-wrap with freshness.ErrAdoptionUnpinnedSuite
			// so the freshness-layer classifier can route this
			// to acu_adoption_total{outcome=unpinned_suite}
			// (SPEC5 §10.4.3) without depending on gpg.
			// errors.Is(err, gpg.ErrUnpinnedSuite) still matches
			// for any caller that prefers the gpg-package
			// sentinel.
			return suiteTrust{}, fmt.Errorf("%w: %w: no [[trusted_signer]] block matches %q",
				ErrUnpinnedSuite, freshness.ErrAdoptionUnpinnedSuite, suite.CanonicalHost)
		}
		if v.acceptAnySigner {
			// SPEC2 §7.6.2 bypass branch. Caller short-circuits the
			// trust + crypto check; only the structural decode
			// remains. trustSet / trustFPs are nil because they have
			// no consumer on this path.
			return suiteTrust{bypass: true}, nil
		}
		// Broad trust: the entire host keyring. Build a copy of the
		// host fingerprint set so the IssuerFingerprint check has
		// something to consult.
		fps := make(map[string]struct{}, len(v.keyring.fingerprints))
		for fp := range v.keyring.fingerprints {
			fps[fp] = struct{}{}
		}
		return suiteTrust{entities: v.keyring.EntityList(), fps: fps}, nil
	}
	union := make(map[string]struct{})
	for _, m := range matched {
		for fp := range m.Fingerprints {
			union[fp] = struct{}{}
		}
	}
	return suiteTrust{entities: v.keyring.Subset(union), fps: union, pinned: true}, nil
}

// requireKnownSignaturesVerify is S1, apt's rule that a bad signature from
// a known key is fatal (VC-1; rulings HD-3, HD-8): every packet of pkts
// (the packets some gpgv checks: anyGpgvChecks) whose issuer key ID names a key in the host
// keyring, a primary or a subkey whatever its usage (the hardening plan's
// Task 9e fix round), must pass its cryptographic check against one of the
// keys holding that key ID: a signing key's by go-crypto's verification of
// its entity, any other key's directly (verifiesDirectly). A packet whose
// check passes but
// whose key or signature is expired or revoked passes (gpgv's EXPKEYSIG and
// REVKEYSIG, which apt ignores beside a good signature); a SignatureError
// fails (an unknown critical notation, on the packet or the key's
// self-signatures: gpgv's BADSIG); a packet whose issuer the keyring lacks
// is ignored (gpgv's NO_PUBKEY), and the next is checked (V-I2:
// TestRequireKnownSignaturesVerify_ContinuesPastAnUnknownKeysPacket).
//
// AIDEV-NOTE: the issuer is the packet's one issuer key ID: layer P
// (sigpacket.go's P4) refuses a packet with none, two, or a fingerprint
// that names another key, so gpgv 2.2, gpgv 2.4, sqv and go-crypto all
// look the key up by the same ID, and the contradiction rule S1 had
// (rulings HD-3, HD-14: an unhashed issuer contradicting the hashed one,
// xi_badsig_issuer_rewritten) is moot; sigpacket.go's note keeps that
// history. openpgp.VerifyDetachedSignature returns a non-nil signature
// exactly when the cryptographic check passed, then reports expiry,
// revocation or an unknown critical notation as its error (go-crypto
// v1.5.2 openpgp/read.go, verifyDetachedSignature and
// checkMessageSignatureDetails, unchanged since v1.4.1). It reads the
// packet's bytes as layer P framed them, never a re-serialization (go-crypto's Serialize re-framed
// lengths in the shortest form, which failed a packet gpgv verifies:
// strict, gone with it). Each candidate key is tried alone: the
// library hashes once and tries every key with that one hash, which only
// the first candidate can pass. The host keyring, not the suite's trust
// set: a client that installed any of the cache's keys sees the BADSIG.
// Re-check all of this when go-crypto is upgraded (the table test and this
// file's tests pin it).
//
// AIDEV-NOTE: S1 reads every known key, not only signing ones (the
// controller's ruling for Task 9e's fix round; the review's 9e-I1). gpgv
// 2.2.4 and 1.4 (ubuntu:18.04, 16.04 and 14.04) check a packet against any
// key of its key ID, whatever its usage, and refuse the anchor on BADSIG,
// where later gpgv and sqv skip a key that cannot sign: t7g5_s_primary (a
// bad packet naming S's certify-only primary) and batch fx21's
// us_bad_primary_plus_good, us_bad_enc_plus_good, us_good_plus_bad_enc and
// us_d_bad_enc_plus_good (U's certify-only primary, U's encryption
// subkey), each beside a good packet: every one of those three images
// refuses them, every other accepts them. S1 is integrity, not crypto
// policy, so HD-19's rule against intersecting S does not apply, and a real
// signer emits no bad packet (no vendor anchor changes). A non-signing key
// is checked by verifiesDirectly, never through
// openpgp.VerifyDetachedSignature: go-crypto looks the key up again by sign
// usage (v1.5.2 openpgp/read.go:528), finds none and fails, which would
// refuse a good packet by such a key that every image accepts
// (us_good_primary_plus_good, us_good_enc_plus_good,
// us_d_good_enc_plus_good). S2 is unchanged: such a packet never counts
// (us_good_primary_alone, us_good_enc_alone: refused, as every current
// image refuses them).
func (v *Verifier) requireKnownSignaturesVerify(signed []byte, pkts []sigPacket) error {
	keyring := v.keyring.EntityList()
	for _, p := range pkts {
		known := keyring.KeysById(p.issuer)
		if len(known) == 0 {
			continue
		}
		keys := keyring.KeysByIdUsage(p.issuer, packet.KeyFlagSign)
		passed := false
		signing := make(map[*packet.PublicKey]bool, len(keys))
		for _, k := range keys {
			signing[k.PublicKey] = true
			if passed {
				continue
			}
			got, _, verr := openpgp.VerifyDetachedSignature(singleKeyRing{entity: k.Entity, pubKey: k.PublicKey},
				bytes.NewReader(signed), bytes.NewReader(p.raw), nil)
			if got != nil && !errors.As(verr, new(pgperrors.SignatureError)) {
				passed = true
			}
		}
		for _, k := range known {
			if passed {
				break
			}
			if !signing[k.PublicKey] {
				passed = verifiesDirectly(k.PublicKey, signed, p.raw)
			}
		}
		if !passed {
			return fmt.Errorf("%w: S1: packet %d, issuer %016X", ErrBadSignature, p.n, p.issuer)
		}
	}
	return nil
}

// verifiesDirectly reports whether raw, one signature packet as layer P
// framed it (v4, a binary or text signature: P's grammar), is pk's good
// signature over signed: the packet's hash over signed (its canonical text
// for a text signature) and the packet's hashed part, checked by pk alone.
// No key usage, expiry or revocation is read, nor an unknown critical
// notation (go-crypto reports one only on its signing-key path, as a
// SignatureError): S1 asks only whether the packet is good, which is what
// gpgv 2.2.4 and 1.4 ask of a key that cannot sign
// (requireKnownSignaturesVerify's note); a critical notation in such a
// packet is unmeasured.
func verifiesDirectly(pk *packet.PublicKey, signed, raw []byte) bool {
	pkt, err := packet.Read(bytes.NewReader(raw))
	if err != nil {
		return false
	}
	sig, ok := pkt.(*packet.Signature)
	if !ok {
		return false
	}
	h, err := sig.PrepareVerify()
	if err != nil {
		return false
	}
	w := h
	switch sig.SigType {
	case packet.SigTypeBinary:
	case packet.SigTypeText:
		w = openpgp.NewCanonicalTextHash(h)
	default:
		return false
	}
	if _, err := w.Write(signed); err != nil {
		return false
	}
	return pk.VerifySignature(h, sig) == nil
}

// s2Hashes are the hash algorithms whose signatures S2 counts (ruling
// HD-18, the security review's C-3, its digest half): SHA-256, SHA-384 and
// SHA-512. Layer P also reads SHA-1 (2), so that a SHA-1 packet beside a
// good one is checked by S1 as gpgv checks it, but it never makes an
// anchor adoptable: every measured apt refuses an anchor whose only
// signature is SHA-1 (x3i_sha1_only).
var s2Hashes = map[byte]bool{8: true, 9: true, 10: true}

// verifyAnyTrusted is S2: it walks pkts (the packets gpgv checks) and
// accepts when one passes BOTH (a) a trust check —
// long-form IssuerFingerprint in trustFPs resolved to its exact key in
// trustSet, or (when AllowShortKeyID is enabled) the legacy 8-byte
// issuer keyid maps to a single key in trustSet whose fingerprint is in
// trustFPs — AND (b) cryptographic verification strictly against that
// exact matched key, and that S2 counts (discount: its hash, apt's
// erasure of it). Coupling these checks to the same packet and exact key
// is the SPEC2 §7.6.3 invariant: a multi-signature block must not satisfy
// the policy with one packet while the library's verifier accepts a
// different packet, nor may a colliding or unpinned key on the same
// entity or elsewhere in trustSet substitute for the trusted fingerprint.
// Each packet is verified as layer P framed it (p.raw), alone.
//
// It returns the signers of the packets it counted (freshness.Signers),
// for the signer downgrade guard (Task 9d): past the first counted packet,
// which decides the acceptance as before, it goes on counting the packets
// after it, each under the same rules, until one's key is strong
// (strongSigner, at the verifier's clock). A later packet that does not
// count changes nothing: the anchor is accepted at the first. It also
// names every packet it examined and did not count (Signers.Uncounted: its
// issuer, and why), so that the guard's WARN can tell a vendor's new key
// the keyring lacks ("not in the trust set") from a stripped signature
// (the final review's F2-I2).
//
// A trusted packet whose signing key the keyring marks as not countable
// (Keyring.uncountableKey: a revocation or a newer binding the cache cannot
// read, which gpgv honours; ruling R2) is not verified: S1 has, and it does
// not count.
//
// Error precedence when no packet is accepted:
//   - If a trusted packet was discounted for a reason that outranks the
//     rest (discount: apt erases it; the keyring's mark on its key), return
//     the first such reason: it names why an otherwise good signature did
//     not count.
//   - If at least one packet's IssuerFingerprint was trusted but
//     none verified (or none was countable), return the last
//     underlying verification error.
//   - Else if at least one trusted-fingerprint packet existed but a
//     candidate failed cryptographically with no usable alternative,
//     return that verification error.
//   - Else if all packets had IssuerFingerprint outside trustFPs,
//     return ErrUntrustedSigner.
//   - Else if all packets lacked IssuerFingerprint AND AllowShortKeyID
//     is disabled, return ErrShortKeyID.
//   - Else (no signature packets at all, or short-keyid fallback ran
//     and matched no key in trustSet), ErrNoUsableSignature.
func (v *Verifier) verifyAnyTrusted(ctx context.Context,
	suite freshness.SuiteRef,
	trustSet openpgp.EntityList,
	trustFPs map[string]struct{},
	signed []byte,
	pkts []sigPacket,
) (freshness.Signers, error) {
	var (
		signers         freshness.Signers
		anyShortKeyID   bool
		anyUntrusted    bool
		sawSignature    bool
		lastVerifyErr   error
		discounted      error // the first reason that outranks lastVerifyErr (discount)
		anyTrustedSeen  bool
		rejectedSigners []string
	)
	// uncount records that S2 did not count pkts[i], and why, in
	// signers.Uncounted.
	uncount := func(i int, why string) {
		issuer := fmt.Sprintf("keyid:%016X", pkts[i].issuer)
		if pkts[i].fpr != nil {
			issuer = "fpr:" + upperFP(pkts[i].fpr)
		}
		signers.Uncounted = append(signers.Uncounted, issuer+" ("+why+")")
	}
	// skip records why S2 does not count pkts[i], a packet it trusts, and
	// says whether it does not (discount).
	skip := func(i int) bool {
		outranks, err := discount(pkts, i)
		switch {
		case err == nil:
			return false
		case !outranks:
			lastVerifyErr = err
		case discounted == nil:
			discounted = err
		}
		uncount(i, err.Error())
		return true
	}
	// uncountableKey records that S2 does not count pkts[i], a packet it
	// trusts, because the keyring marks its signing key fp (uppercase; "" when
	// the entity holds no key of its key ID) as revoked or expired by a
	// signature the cache cannot read (Keyring.uncountableKey, ruling R2:
	// every gpgv-based apt refuses the anchor, REVKEYSIG or EXPKEYSIG), and
	// says whether it does. It outranks a verification error as discount's
	// reasons do: S1 has verified the packet (its key is known), so it names
	// why a good signature did not count.
	now := time.Now()
	if v.now != nil {
		now = v.now()
	}
	uncountableKey := func(fp string, i int) bool {
		why := v.keyring.uncountableKey(fp, now)
		if why == nil {
			return false
		}
		err := fmt.Errorf("S2: packet %d: its key %s is not counted: %w", pkts[i].n, fp, why)
		if discounted == nil {
			discounted = err
		}
		uncount(i, err.Error())
		return true
	}
	// count records pkts[i], a packet S2 counts, as made by matched (the
	// exact key S2 verified it with), and says whether that key is strong:
	// S2 is done.
	//
	// AIDEV-NOTE: Task 9d. The anchor is accepted at the first counted
	// packet, as before; the loop goes on only to find a strong signer for
	// the downgrade guard, so a later packet's failure, discount or mark
	// must never change the verdict (the switch below runs only when
	// nothing counted). The short key ID fallback's log stays the accepting
	// packet's.
	count := func(sig *packet.Signature, matched trustedKey) bool {
		fp, strong, why := signerStrength(matched, sig.CreationTime, now)
		if strong {
			signers.Strong = fp
			signers.Counted = append(signers.Counted, fp)
			return true
		}
		signers.Counted = append(signers.Counted, fp+" (not strong: "+why+")")
		return false
	}
	for i, p := range pkts {
		sawSignature = true

		var (
			matched trustedKey
			short   bool
		)
		// Short-keyid fallback (SPEC2 §7.6.3): a real-world signer
		// (notably Docker, Microsoft) may omit the IssuerFingerprint
		// subpacket 33 and carry only the legacy 8-byte issuer keyid.
		// When AllowShortKeyID is enabled, resolve the keyid strictly
		// against keys in trustSet whose fingerprint is in trustFPs;
		// on a unique match we bind verification to that exact key.
		// The narrowing from any matched [[trusted_signer]] block
		// still applies per fingerprint, not merely per entity.
		if p.fpr == nil {
			anyShortKeyID = true
			if !v.allowShortKeyID {
				rejectedSigners = append(rejectedSigners, fmt.Sprintf("keyid:%016X", p.issuer))
				uncount(i, "a short key ID alone, refused: allow_short_keyid is off")
				continue
			}
			var (
				found bool
				err   error
			)
			matched, found, err = findUniqueKeyByKeyID(trustSet, trustFPs, p.issuer)
			if errors.Is(err, ErrAmbiguousKeyID) {
				// More than one trusted key claims this keyid:
				// refuse rather than guess. Record as a verify
				// error so the switch below surfaces it with
				// proper precedence.
				anyTrustedSeen = true
				lastVerifyErr = err
				uncount(i, err.Error())
				continue
			}
			if !found {
				anyUntrusted = true
				rejectedSigners = append(rejectedSigners, fmt.Sprintf("keyid:%016X", p.issuer))
				uncount(i, untrustedIssuer)
				continue
			}
			short = true
		} else {
			issuerFP := upperFP(p.fpr)
			var found bool
			if _, ok := trustFPs[issuerFP]; ok {
				matched, found = findKeyByFingerprint(trustSet, issuerFP)
			}
			if !found {
				anyUntrusted = true
				rejectedSigners = append(rejectedSigners, "fpr:"+issuerFP)
				uncount(i, untrustedIssuer)
				continue
			}
		}

		anyTrustedSeen = true
		if skip(i) || uncountableKey(matched.fp, i) {
			continue
		}
		// Verify this one packet in isolation, as framed, strictly against
		// the exact resolved key: the key that satisfied the trust and
		// uncountableKey checks is the only key go-crypto may verify with.
		sig, _, verr := openpgp.VerifyDetachedSignature(
			matched.keyRing(),
			bytes.NewReader(signed),
			bytes.NewReader(p.raw),
			v.sigConfig(),
		)
		if verr != nil {
			lastVerifyErr = verr
			uncount(i, "not verified: "+verr.Error())
			continue
		}
		if short && len(signers.Counted) == 0 {
			// The packet that accepts the anchor, as before Task 9d.
			v.logShortKeyIDFallbackOnce(ctx, suite, matched.entity, p.issuer)
		}
		if count(sig, matched) {
			return signers, nil
		}
	}
	if len(signers.Counted) > 0 {
		return signers, nil // accepted, no counted packet's key strong
	}
	switch {
	case !sawSignature:
		return signers, ErrNoUsableSignature
	case anyTrustedSeen && discounted != nil:
		return signers, fmt.Errorf("signature verification failed: %w", discounted)
	case anyTrustedSeen && lastVerifyErr != nil:
		return signers, fmt.Errorf("signature verification failed: %w", lastVerifyErr)
	case anyUntrusted:
		v.logUntrustedSignerOnce(ctx, suite, rejectedSigners)
		return signers, fmt.Errorf("%w: IssuerFingerprint not in trust set", ErrUntrustedSigner)
	case anyShortKeyID && !v.allowShortKeyID:
		return signers, ErrShortKeyID
	default:
		return signers, ErrNoUsableSignature
	}
}

// untrustedIssuer is why Signers.Uncounted names a packet whose issuer the
// suite's trust set lacks: the key the keyring does not hold (or a pin
// excludes) — after a vendor's key rotation, its new key.
const untrustedIssuer = "not in the trust set: a key the keyring lacks, or a pin excludes"

// signerStrength reports whether matched — the exact key that verified a
// counted packet made at made — is strong at now (strongSigner), else why
// not, returning matched's 40-char uppercase fingerprint.
func signerStrength(matched trustedKey, made, now time.Time) (fp string, strong bool, why string) {
	keys := matched.keyRing().KeysByIdUsage(matched.pubKey.KeyId, packet.KeyFlagSign)
	if len(keys) == 0 {
		return matched.fp, false, "no signing key of its fingerprint"
	}
	if ok, w := strongSigner(keys[0], made, now); !ok {
		return matched.fp, false, w
	}
	return matched.fp, true, ""
}

// sigConfig is the go-crypto configuration S2 verifies a packet with: nil
// (the defaults, the wall clock) unless a test set the verifier's clock
// (now). go-crypto's detached verification reads only its time and its
// known notations (none either way). S1 needs none: it passes an expired
// or revoked key's good signature whatever the time, as gpgv's EXPKEYSIG
// and REVKEYSIG.
func (v *Verifier) sigConfig() *packet.Config {
	if v.now == nil {
		return nil
	}
	return &packet.Config{Time: v.now}
}

// uncountable is S2's refusal of a trusted packet whose hash it does not
// count (s2Hashes).
func uncountable(p sigPacket) error {
	return fmt.Errorf("S2: packet %d: hash algorithm %d is never counted (SHA-1: ruling HD-18)", p.n, p.hashAlgo)
}

// discount says why S2 does not count pkts[i] (pkts are the packets gpgv
// checks; S2 trusts pkts[i]), or nil when it counts it:
//
//   - its hash is not one of s2Hashes (SHA-1: ruling HD-18): uncountable;
//   - debian:13's sqv does not read it (the re-review's A-RC1): Sequoia's
//     parser refuses one of its subpackets (sigPacket.sqvFault), so sqv
//     reads the packet as unknown and does not count it;
//   - apt erases it (the re-review's A-RC2): a later packet of pkts, by
//     the same key, has a hash apt distrusts (erasedBy).
//
// The last two outrank a verification error at the refusal: each names why
// an otherwise good signature did not count. Not counting a packet sqv
// does not read, rather than refusing the anchor, is what every apt does
// beside another good packet (y_goodmalformed_plus_good, accepted by all
// six: sqv counts the other one, gpgv reads both).
//
// AIDEV-NOTE: the erasure is apt's, not gpgv's: methods/gpgv.cc (2.2.4
// :245-250, 3.2.0 :293-302) erases every Signers.Good entry of a key at
// that key's VALIDSIG with an untrusted digest, and gpgv writes each
// packet's GOODSIG before its VALIDSIG, packet by packet, so only good
// signatures BEFORE the SHA-1 packet are erased (x3i_sha1_plus_good, SHA-1
// first, is accepted by every apt; e_good_then_sha1A is refused by the five
// gpgv-based apt; debian:13's sqv ignores the SHA-1 packet and accepts
// both). The key is the signing (sub)key: apt's IsTheSameKey compares the
// VALIDSIG fingerprint's long key ID with the GOODSIG's, and P4 makes a
// packet's one issuer key ID the key every reader takes, so the issuers
// are compared. The later packet need not be trusted for the suite: gpgv
// writes a VALIDSIG for every good packet of a key in its keyring, and a
// key whose good signature S2 trusts is one; S1 has verified the later
// packet (it is gpgv-checked and its key is known), so it is a good one.
func discount(pkts []sigPacket, i int) (outranks bool, err error) {
	p := pkts[i]
	if !s2Hashes[p.hashAlgo] {
		return false, uncountable(p)
	}
	if p.sqvFault != "" {
		return true, fmt.Errorf("S2: packet %d: sqv does not read it: %s, which Sequoia's parser refuses, so debian:13's sqv reads the packet as unknown and does not count it", p.n, p.sqvFault)
	}
	if q, ok := erasedBy(pkts, i); ok {
		return true, fmt.Errorf("S2: packet %d: apt erases it: packet %d, by the same key %016X, has hash algorithm %d (SHA-1), "+
			"and apt drops every good signature of a key it has read when that key's VALIDSIG has a hash it distrusts", p.n, q.n, p.issuer, q.hashAlgo)
	}
	return false, nil
}

// erasedBy returns the first packet after pkts[i] in pkts (the packets
// gpgv checks) by the same key whose hash apt distrusts
// (aptUntrustedDigest), and whether there is one: the packet at whose
// VALIDSIG apt erases pkts[i]'s good signature (discount).
func erasedBy(pkts []sigPacket, i int) (sigPacket, bool) {
	for _, q := range pkts[i+1:] {
		if q.issuer == pkts[i].issuer && aptUntrustedDigest(q.hashAlgo) {
			return q, true
		}
	}
	return sigPacket{}, false
}

// aptUntrustedDigest reports whether apt's methods/gpgv.cc distrusts a
// VALIDSIG whose hash algorithm is h, by default: its Digests table, the
// same in apt 2.2.4 to 3.2.0, trusts ids 4 to 11 (four reserved ids,
// SHA-256, SHA-384, SHA-512 and SHA-224) and distrusts every other id — 0,
// MD5, SHA-1, RIPE-MD/160, and any id past the table (FindDigest's
// fallback, "Invalid digest"). Of the hashes layer P reads, SHA-1 alone.
func aptUntrustedDigest(h byte) bool { return h < 4 || h > 11 }

// trustedKey identifies one specific key (primary key or subkey) on an
// entity in the suite's trust set, together with its 40-char uppercase
// fingerprint.
type trustedKey struct {
	entity *openpgp.Entity
	pubKey *packet.PublicKey
	fp     string
}

func (k trustedKey) keyRing() singleKeyRing {
	return singleKeyRing{entity: k.entity, pubKey: k.pubKey}
}

// singleKeyRing adapts one (entity, publicKey) pair to openpgp.KeyRing,
// exposing only that exact key (delegating usage-flag filtering to
// openpgp.EntityList.KeysByIdUsage). Passing it to
// openpgp.VerifyDetachedSignature binds cryptographic verification and
// checkMessageSignatureDetails strictly to that key, even when another
// entity in trustSet or another key on the same entity shares its 8-byte
// key ID.
type singleKeyRing struct {
	entity *openpgp.Entity
	pubKey *packet.PublicKey
}

func (r singleKeyRing) KeysById(id uint64) []openpgp.Key {
	var out []openpgp.Key
	for _, k := range (openpgp.EntityList{r.entity}).KeysById(id) {
		if k.PublicKey == r.pubKey {
			out = append(out, k)
		}
	}
	return out
}

func (r singleKeyRing) KeysByIdUsage(id uint64, requiredUsage byte) []openpgp.Key {
	var out []openpgp.Key
	for _, k := range (openpgp.EntityList{r.entity}).KeysByIdUsage(id, requiredUsage) {
		if k.PublicKey == r.pubKey {
			out = append(out, k)
		}
	}
	return out
}

func (r singleKeyRing) DecryptionKeys() []openpgp.Key { return nil }

// findKeyByFingerprint resolves the exact primary key or subkey in list
// whose 40-char uppercase fingerprint equals fp.
func findKeyByFingerprint(list openpgp.EntityList, fp string) (trustedKey, bool) {
	for _, e := range list {
		if e.PrimaryKey != nil && upperFP(e.PrimaryKey.Fingerprint) == fp {
			return trustedKey{entity: e, pubKey: e.PrimaryKey, fp: fp}, true
		}
		for _, sub := range e.Subkeys {
			if sub.PublicKey != nil && upperFP(sub.PublicKey.Fingerprint) == fp {
				return trustedKey{entity: e, pubKey: sub.PublicKey, fp: fp}, true
			}
		}
	}
	return trustedKey{}, false
}

// findUniqueKeyByKeyID looks up a short 8-byte issuer keyid against
// the given EntityList, restricted strictly to primary keys and subkeys
// whose 40-char uppercase fingerprint is in trustFPs. Returns
// (key, true, nil) on exactly one matching trusted key, (zero, false, nil)
// on no match, and (zero, false, ErrAmbiguousKeyID) when two or more
// trusted keys (across distinct entities or within the same entity) share
// keyID.
//
// Uniqueness matters because the short-keyid fallback exists precisely
// to make trust decisions on the 8-byte keyid alone — collisions
// (whether adversarial "Evil 32"-style fingerprints or operator-
// staged duplicates) would let the wrong key stand in for the
// intended signer. Failing closed on ambiguity is the only safe
// behavior; AllowShortKeyID=false (the strict posture) can be set if
// the ambiguity itself is intentional.
func findUniqueKeyByKeyID(list openpgp.EntityList, trustFPs map[string]struct{}, keyID uint64) (trustedKey, bool, error) {
	var (
		matched trustedKey
		found   bool
	)
	check := func(e *openpgp.Entity, pk *packet.PublicKey) error {
		if pk == nil || pk.KeyId != keyID {
			return nil
		}
		fp := upperFP(pk.Fingerprint)
		if _, ok := trustFPs[fp]; !ok {
			return nil
		}
		if found {
			return ErrAmbiguousKeyID
		}
		matched = trustedKey{entity: e, pubKey: pk, fp: fp}
		found = true
		return nil
	}
	for _, e := range list {
		if err := check(e, e.PrimaryKey); err != nil {
			return trustedKey{}, false, err
		}
		for _, sub := range e.Subkeys {
			if err := check(e, sub.PublicKey); err != nil {
				return trustedKey{}, false, err
			}
		}
	}
	return matched, found, nil
}

// logUntrustedSignerOnce emits one INFO log per (canonical_host,
// suite_path) per process (and again once its set has started over past
// onceSetMax suites) the first time we reject every signature on a suite
// for "issuer not in trust set." Subsequent rejections for the same suite
// stay silent — the goal is a one-line breadcrumb the
// operator can grep for to learn WHICH key fingerprint they need to
// install, not a per-tick log flood. rejected carries the rejected
// signers as "fpr:<40-hex>" (long fingerprint form) or "keyid:<16-hex>"
// (short-keyid form, when subpacket 33 was absent and the keyid did
// not resolve in the trust set).
func (v *Verifier) logUntrustedSignerOnce(ctx context.Context, suite freshness.SuiteRef, rejected []string) {
	key := suite.CanonicalHost + "|" + suite.SuitePath
	if !v.untrustedSignerLogged.first(key) {
		return
	}
	observability.AdoptionLogger(ctx, v.logger).Info("adoption_untrusted_signer",
		"canonical_host", suite.CanonicalHost,
		"suite_path", suite.SuitePath,
		"rejected_signers", rejected,
	)
}

// logShortKeyIDFallbackOnce emits one INFO log per (canonical_host,
// suite_path) per process (and again once its set has started over past
// onceSetMax suites) the first time we accept a signature via the
// short-keyid fallback. Subsequent acceptances for the same
// suite stay silent — this keeps the log surface a finite inventory
// of "which repos rely on the legacy form" rather than a per-check
// noise stream.
func (v *Verifier) logShortKeyIDFallbackOnce(ctx context.Context, suite freshness.SuiteRef, matched *openpgp.Entity, keyID uint64) {
	key := suite.CanonicalHost + "|" + suite.SuitePath
	if !v.shortKeyIDLogged.first(key) {
		return
	}
	observability.AdoptionLogger(ctx, v.logger).Info("adoption_short_keyid_fallback",
		"canonical_host", suite.CanonicalHost,
		"suite_path", suite.SuitePath,
		"issuer_keyid", fmt.Sprintf("%016X", keyID),
		"matched_fingerprint", upperFP(matched.PrimaryKey.Fingerprint),
	)
}

// logUnverifiedSignerOnce emits one INFO log per (canonical_host,
// suite_path) per process (and again once its set has started over past
// onceSetMax suites) the first time accept_any_signer's bypass branch
// accepts a suite. Subsequent acceptances for the same suite
// stay silent. The signer field names the first signature packet's
// IssuerFingerprint ("fpr:<40-hex>") or, when it has none, its issuer key
// ID ("keyid:<16-hex>": layer P gives every packet one), so operators have
// an audit trail of which signers their fleet has effectively trusted
// under the relaxation.
func (v *Verifier) logUnverifiedSignerOnce(ctx context.Context, suite freshness.SuiteRef, first sigPacket) {
	key := suite.CanonicalHost + "|" + suite.SuitePath
	if !v.unverifiedSignerLogged.first(key) {
		return
	}
	signer := fmt.Sprintf("keyid:%016X", first.issuer)
	if first.fpr != nil {
		signer = "fpr:" + upperFP(first.fpr)
	}
	observability.AdoptionLogger(ctx, v.logger).Info("adoption_unverified_signer",
		"canonical_host", suite.CanonicalHost,
		"suite_path", suite.SuitePath,
		"signer", signer,
	)
}
