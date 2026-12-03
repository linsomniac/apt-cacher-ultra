package freshness

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/linsomniac/apt-cacher-ultra/internal/simtest"
)

// A split archive can omit whole architectures. Once it has served a full
// index, a temporary 404 for the next generation must not drop the group.
func TestAdoptionKeepsPreviouslyServedIndexGroup(t *testing.T) {
	ctx := context.Background()
	env := newAdoptionTestEnv(t)
	suite := env.suite
	trackSuite(t, env.cache, suite)
	ad := newReconcileAdopter(t, env, nil)
	base := suite.CanonicalScheme + "://" + suite.CanonicalHost + suite.SuitePath + "/"
	const group = "main/binary-riscv64/Packages"
	const foreign = "main/binary-armhf/Packages.gz"
	index := func(hash string) []byte {
		return gzipBytes(fakePackagesStanzas(map[string]string{"pool/lab.deb": strings.Repeat(hash, 64)}))
	}
	run := func(members map[string][]byte) error {
		release, _ := makeRelease(members)
		return ad.Run(ctx, suite, simtest.ClearsignedFixture(string(release)), "", "")
	}
	members := map[string][]byte{
		group + ".gz": index("a"), foreign: index("b"),
		"main/i18n/Translation-en": []byte("translation"),
	}
	env.fetcher.put(base+group+".gz", members[group+".gz"])
	env.fetcher.put(base+"main/i18n/Translation-en", members["main/i18n/Translation-en"])
	env.fetcher.fail404(base + foreign)
	if err := run(members); err != nil {
		t.Fatal(err)
	}
	old := currentID(t, env.cache, suite)
	// The codec changed, the logical target did not.
	delete(members, group+".gz")
	members[group] = fakePackagesStanzas(map[string]string{"pool/next.deb": strings.Repeat("c", 64)})
	env.fetcher.fail404(base + group)
	if err := run(members); !errors.Is(err, ErrAdoptionGuardFailed) || currentID(t, env.cache, suite) != old {
		t.Fatalf("missing group: adoption = %v, want previous snapshot %d retained", err, old)
	}
	env.fetcher.mu.Lock()
	delete(env.fetcher.errFor, base+group)
	env.fetcher.mu.Unlock()
	env.fetcher.put(base+group, members[group])
	if err := run(members); err != nil || currentID(t, env.cache, suite) == old {
		t.Fatalf("after upstream recovery: adoption = %v, want new snapshot", err)
	}
	delete(members, group)
	if err := run(members); err != nil {
		t.Fatalf("upstream withdrew the index from the Release: %v", err)
	}
}

func TestReconcileMissingBinaryIndexInExistingSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		companion                 string
		wantAutomatic, wantRepair bool
		allowlist                 []string
	}{
		{"directory release", "main/binary-riscv64/Release", true, true, nil},
		{"different component", "contrib/binary-riscv64/Release", false, true, nil},
		{"explicit exclusion", "main/binary-riscv64/Release", false, false, []string{"amd64"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			env := newAdoptionTestEnv(t)
			suite := env.suite
			trackSuite(t, env.cache, suite)
			ad := newReconcileAdopter(t, env, tc.allowlist)
			base := suite.CanonicalScheme + "://" + suite.CanonicalHost + suite.SuitePath + "/"
			const target = "main/binary-riscv64/Packages.gz"
			index := gzipBytes(fakePackagesStanzas(map[string]string{"pool/lab.deb": strings.Repeat("a", 64)}))
			release, hashes := makeRelease(map[string][]byte{target: index, tc.companion: []byte("Architecture: riscv64\n")})
			env.fetcher.put(base+tc.companion, []byte("Architecture: riscv64\n"))
			env.fetcher.fail404(base + target)
			if err := ad.Run(ctx, suite, simtest.ClearsignedFixture(string(release)), "", ""); err != nil {
				t.Fatalf("per-directory Release alone blocked first adoption: %v", err)
			}
			id := currentID(t, env.cache, suite)
			if _, pending, err := ad.reconcilePending(ctx, suite, id); err != nil || pending != tc.wantAutomatic {
				t.Fatalf("automatic repair pending = %v, %v; want %v", pending, err, tc.wantAutomatic)
			}
			env.fetcher.mu.Lock()
			delete(env.fetcher.errFor, base+target)
			env.fetcher.mu.Unlock()
			env.fetcher.put(base+target, index)
			n, err := ad.ReconcileSnapshot(ctx, suite, id, !tc.wantAutomatic)
			wantCount := 0
			if tc.wantRepair {
				wantCount = 1
			}
			if err != nil || n != wantCount || currentID(t, env.cache, suite) != id {
				t.Fatalf("reconciled %d members, %v; wanted repair = %v", n, err, tc.wantRepair)
			}
			paths := snapshotPaths(t, env.cache, id)
			if tc.wantRepair && (paths[target] != hashes[target] || paths[byHashPath(target, "SHA256", hashes[target])] != hashes[target]) {
				t.Fatal("expected the verified canonical index and its by-hash alias in the original snapshot")
			}
			if !tc.wantRepair && paths[target] != "" {
				t.Fatal("reconciled a filtered index")
			}
		})
	}
}

func TestBinaryPatchIndexNeedsAFullVariant(t *testing.T) {
	const group = "main/binary-riscv64/Packages"
	declared := []ReleaseMember{{Path: group + ".xz"}, {Path: group + ".diff/Index"}}
	for _, tc := range []struct {
		name        string
		paths       []string
		wantMissing bool
	}{
		{"patch available", []string{group + ".diff/Index"}, true},
		{"different component", []string{"contrib/binary-riscv64/Packages.diff/Index"}, false},
		{"patch and full", []string{group + ".diff/Index", group + ".xz"}, false},
		{"neither ever served", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fetched []ReleaseMember
			for _, p := range tc.paths {
				fetched = append(fetched, ReleaseMember{Path: p})
			}
			got := missingRequestableIndexGroups(testDistsSuite, declared, fetched, indexRequirements{})
			if tc.wantMissing && (len(got) != 1 || got[0] != group) || !tc.wantMissing && len(got) != 0 {
				t.Fatalf("missing groups = %v, want missing %v", got, tc.wantMissing)
			}
		})
	}
}

// An archive can begin serving a previously absent target by hash before
// its canonical path works. The new patch manifest can make this target
// mandatory, so the old path-first optimization must not hide that copy.
func TestNewPatchIndexKeepsFullIndexByHashProbe(t *testing.T) {
	const group = "main/binary-riscv64/Packages"
	full := ReleaseMember{Path: group + ".gz"}
	prior := &priorMembers{declared: map[string]struct{}{full.Path: {}}}
	declared := memberDeclarations([]ReleaseMember{full, {Path: group + ".diff/Index"}})
	var ad Adopter
	if probe := ad.memberProbeFor(SuiteRef{SuitePath: testDistsSuite}, full, true, prior, declared); probe != probeByHashFirst {
		t.Fatalf("probe = %v; want by-hash first for the full index", probe)
	}
}
