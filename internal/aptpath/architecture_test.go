package aptpath

import "testing"

func TestFilteredArchitecture_Compressors(t *testing.T) {
	const (
		distsSuite    = "/ubuntu/dists/noble"
		flatSuite     = "/repo"
		flatTwinSuite = "/repo/."
	)

	cases := []struct {
		name         string
		suite        string
		path         string
		wantArch     string
		wantFiltered bool
	}{
		// Binary Packages across newly added compressors (.zst, .lz4, .lzma).
		{"binary-Packages.zst", distsSuite, "main/binary-arm64/Packages.zst", "arm64", true},
		{"binary-Packages.lz4", distsSuite, "main/binary-arm64/Packages.lz4", "arm64", true},
		{"binary-Packages.lzma", distsSuite, "main/binary-arm64/Packages.lzma", "arm64", true},
		{"d-i-binary-Packages.zst", distsSuite, "main/debian-installer/binary-riscv64/Packages.zst", "riscv64", true},

		// Component Sources across .zst, .lz4, .lzma.
		{"source-Sources.zst", distsSuite, "main/source/Sources.zst", "source", true},
		{"source-Sources.lz4", distsSuite, "main/source/Sources.lz4", "source", true},
		{"source-Sources.lzma", distsSuite, "main/source/Sources.lzma", "source", true},

		// Flat root Sources across .zst, .lz4, .lzma (and dists negative cases).
		{"flat-Sources.zst", flatSuite, "Sources.zst", "source", true},
		{"flat-Sources.lz4", flatSuite, "Sources.lz4", "source", true},
		{"flat-Sources.lzma", flatSuite, "Sources.lzma", "source", true},
		{"flat-twin-Sources.zst", flatTwinSuite, "Sources.zst", "source", true},
		{"dists-root-Sources.zst", distsSuite, "Sources.zst", "", false},
		{"flat-Packages.zst-unfiltered", flatSuite, "Packages.zst", "", false},

		// Optional per-arch members across .zst, .lz4, .lzma.
		{"contents-root.zst", distsSuite, "Contents-arm64.zst", "arm64", true},
		{"contents-component.lz4", distsSuite, "main/Contents-arm64.lz4", "arm64", true},
		{"contents-udeb.lzma", distsSuite, "main/Contents-udeb-ppc64el.lzma", "ppc64el", true},
		{"contents-flat.zst", flatSuite, "Contents-riscv64.zst", "riscv64", true},
		{"cnf-commands.zst", distsSuite, "main/cnf/Commands-arm64.zst", "arm64", true},
		{"cnf-commands.lz4", distsSuite, "main/cnf/Commands-arm64.lz4", "arm64", true},
		{"cnf-commands.lzma", distsSuite, "main/cnf/Commands-arm64.lzma", "arm64", true},
		{"dep11-components.zst", distsSuite, "main/dep11/Components-arm64.yml.zst", "arm64", true},
		{"dep11-components.lz4", distsSuite, "main/dep11/Components-arm64.yml.lz4", "arm64", true},
		{"dep11-components.lzma", distsSuite, "main/dep11/Components-arm64.yml.lzma", "arm64", true},

		// Pseudo-arch "all" stays exempt across all compressors.
		{"binary-all-Packages.zst", distsSuite, "main/binary-all/Packages.zst", "", false},
		{"contents-all.lz4", distsSuite, "main/Contents-all.lz4", "", false},
		{"contents-udeb-all.lzma", distsSuite, "main/Contents-udeb-all.lzma", "", false},
		{"cnf-commands-all.zst", distsSuite, "main/cnf/Commands-all.zst", "", false},
		{"dep11-components-all.yml.zst", distsSuite, "main/dep11/Components-all.yml.zst", "", false},

		// Unknown extensions and non-matching paths remain unfiltered.
		{"binary-Packages.br", distsSuite, "main/binary-arm64/Packages.br", "", false},
		{"source-Sources.br", distsSuite, "main/source/Sources.br", "", false},
		{"flat-Sources.br", flatSuite, "Sources.br", "", false},
		{"contents-unknown-ext", distsSuite, "Contents-arm64.br", "", false},
		{"cnf-unknown-ext", distsSuite, "main/cnf/Commands-arm64.br", "", false},
		{"dep11-unknown-ext", distsSuite, "main/dep11/Components-arm64.yml.br", "", false},
		{"pdiff-patch.zst", distsSuite, "main/binary-arm64/Packages.diff/2026-05-09-1234.56.zst", "", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotArch, gotFiltered := FilteredArchitecture(tc.suite, tc.path)
			if gotArch != tc.wantArch || gotFiltered != tc.wantFiltered {
				t.Errorf("FilteredArchitecture(%q, %q) = (%q, %v), want (%q, %v)",
					tc.suite, tc.path, gotArch, gotFiltered, tc.wantArch, tc.wantFiltered)
			}
		})
	}
}

// TestFilteredArchitecture_MatchesFlatIndexExts keeps the architecture
// filter's compressed-suffix coverage aligned with flatIndexExts across
// every filtered path shape.
func TestFilteredArchitecture_MatchesFlatIndexExts(t *testing.T) {
	const (
		distsSuite = "/debian/dists/trixie"
		flatSuite  = "/repo"
	)
	exts := append([]string{""}, flatIndexExts...)
	shapes := []struct {
		suite    string
		stem     string
		wantArch string
	}{
		{distsSuite, "main/binary-arm64/Packages", "arm64"},
		{distsSuite, "main/source/Sources", "source"},
		{flatSuite, "Sources", "source"},
		{distsSuite, "Contents-arm64", "arm64"},
		{distsSuite, "main/Contents-udeb-arm64", "arm64"},
		{distsSuite, "main/cnf/Commands-arm64", "arm64"},
		{distsSuite, "main/dep11/Components-arm64.yml", "arm64"},
	}
	for _, s := range shapes {
		for _, ext := range exts {
			p := s.stem + ext
			gotArch, gotFiltered := FilteredArchitecture(s.suite, p)
			if gotArch != s.wantArch || !gotFiltered {
				t.Errorf("FilteredArchitecture(%q, %q) = (%q, %v), want (%q, true)",
					s.suite, p, gotArch, gotFiltered, s.wantArch)
			}
		}
	}
}
