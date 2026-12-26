package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestLoad_HtpasswdFile_ValidatesBcryptAndRedactsSecrets(t *testing.T) {
	valid, err := bcrypt.GenerateFromPassword([]byte("test-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatalf("bcrypt: %v", err)
	}
	body := strings.TrimPrefix(string(valid), "$2a$")
	suffix53 := string(valid[7:])

	t.Run("accepts_valid_bcrypt_variants", func(t *testing.T) {
		dir := t.TempDir()
		htp := filepath.Join(dir, "admin.htpasswd")
		content := strings.Join([]string{
			"# comment",
			"alice:$2a$" + body,
			"bob:$2b$" + body,
			"carol:$2y$" + body,
		}, "\n") + "\n"
		if err := os.WriteFile(htp, []byte(content), 0o600); err != nil {
			t.Fatalf("write htpasswd: %v", err)
		}
		cfgPath := writeTOML(t, dir, "config.toml", fmt.Sprintf(
			"[cache]\ndir = %q\n[admin]\nhtpasswd_file = %q\n", dir, htp))
		if _, err := Load(cfgPath); err != nil {
			t.Fatalf("Load valid htpasswd: %v", err)
		}
	})

	rejectCases := []struct {
		name   string
		line   string
		secret string
	}{
		{"plaintext", "admin:SuperSecretStartupPass", "SuperSecretStartupPass"},
		{"sha512_crypt", "admin:$6$rounds=5000$salt$VerySecretSha512Digest", "VerySecretSha512Digest"},
		{"apr1_md5", "admin:$apr1$mysalt$SecretMD5Digest", "SecretMD5Digest"},
		{"sha1", "admin:{SHA}SecretSHA1Digest=", "SecretSHA1Digest"},
		{"truncated_2y", "admin:$2y$10$ShortSecretValue", "ShortSecretValue"},
		{"59_char_2y", "admin:$2y$04$" + suffix53[:52], suffix53[:52]},
		{"61_char_2y", "admin:$2y$04$" + suffix53 + "Z", suffix53},
		{"cost_too_high", "admin:$2y$99$" + suffix53, suffix53},
		{"cost_too_low", "admin:$2y$03$" + suffix53, suffix53},
		{"cost_non_digit", "admin:$2y$pw$" + suffix53, "pw"},
		{"cost_signed", "admin:$2y$+4$" + suffix53, "+4"},
		{"missing_cost_delim", "admin:$2y$10X" + suffix53, suffix53},
		{"invalid_salt_char", "admin:$2y$04$!badSalt01234567890123" + suffix53[22:], "badSalt"},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			htp := filepath.Join(dir, "admin.htpasswd")
			if err := os.WriteFile(htp, []byte(tc.line+"\n"), 0o600); err != nil {
				t.Fatalf("write htpasswd: %v", err)
			}
			cfgPath := writeTOML(t, dir, "config.toml", fmt.Sprintf(
				"[cache]\ndir = %q\n[admin]\nhtpasswd_file = %q\n", dir, htp))
			_, err := Load(cfgPath)
			if err == nil {
				t.Fatalf("Load accepted invalid htpasswd (%s)", tc.name)
			}
			if !strings.Contains(err.Error(), "admin.htpasswd_file") || !strings.Contains(err.Error(), "line 1:") {
				t.Errorf("error %q should name admin.htpasswd_file and line 1", err.Error())
			}
			if strings.Contains(err.Error(), tc.secret) {
				t.Errorf("error %q leaked secret %q", err.Error(), tc.secret)
			}
		})
	}
}
