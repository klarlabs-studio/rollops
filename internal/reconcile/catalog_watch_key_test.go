package reconcile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.klarlabs.de/rollops/internal/app/deploy"
	"go.klarlabs.de/rollops/internal/domain/provenance"
)

// keyedAdmission stands in for cosign with one trusted key: it admits only an
// image signed by that key. signer is the key the declared image was signed
// with; used records every key a verification ran with.
type keyedAdmission struct {
	key, signer string
	used        *[]string
}

func (k keyedAdmission) verify() error {
	*k.used = append(*k.used, k.key)
	if k.key != k.signer {
		return errors.New("signature does not verify: no signatures found for key " + k.key)
	}
	return nil
}

func (k keyedAdmission) Admit(context.Context, string, provenance.SourceRevision) (string, error) {
	if err := k.verify(); err != nil {
		return "", err
	}
	return "built by https://github.com/klarlabs-studio/kiln@0.10.0 from 0123456", nil
}

func (k keyedAdmission) AdmitBuilt(context.Context, string, string) (string, string, error) {
	if err := k.verify(); err != nil {
		return "", "", err
	}
	return "0123456789abcdef0123456789abcdef01234567", "built by https://github.com/klarlabs-studio/kiln@0.10.0 from 0123456", nil
}

// keyedWatch is a declared-release watch whose image was signed by signer, with
// the fleet admission trusting fleet.pub and a factory for watch keys.
func keyedWatch(t *testing.T, signer, watchKey string) (declaredWatch, *[]string) {
	t.Helper()
	used := &[]string{}
	fleet := keyedAdmission{key: "/keys/fleet.pub", signer: signer, used: used}
	d := newDeclaredWatch(t, fleet, WithWatchKeyAdmission(func(path string) deploy.Admission {
		return keyedAdmission{key: path, signer: signer, used: used}
	}))
	d.w.repos[0].spec.AdmissionKeyFile = watchKey
	d.allowDeclare()
	return d, used
}

// ADR-0013: a watch with its own key admits the images that key signed, and
// verifies with that key alone.
func TestCatalogWatchAdmitsWithItsOwnKey(t *testing.T) {
	d, used := keyedWatch(t, "/keys/app.pub", "/keys/app.pub")
	if out := d.tick(t); out.Err != nil || len(d.target.applied) != 1 || d.releases(t) != 1 {
		t.Fatalf("declaration signed with the watch key was not admitted: %+v, releases %d", out, d.releases(t))
	}
	if strings.Join(*used, ",") != "/keys/app.pub" {
		t.Fatalf("verified with %q, want the watch key alone", *used)
	}
}

// A key mismatch is refused, and nothing falls back to the fleet key.
func TestCatalogWatchRefusesAnImageItsKeyDidNotSign(t *testing.T) {
	d, used := keyedWatch(t, "/keys/fleet.pub", "/keys/app.pub")
	out := d.tick(t)
	if out.Err == nil || !errors.Is(out.Err, deploy.ErrDeclarationRefused) || !strings.Contains(out.Err.Error(), "signature does not verify") {
		t.Fatalf("outcome error = %v, want a signature refusal", out.Err)
	}
	if d.releases(t) != 0 || len(d.target.applied) != 0 {
		t.Fatalf("refused declaration reached the catalog or target: releases %d, applies %d", d.releases(t), len(d.target.applied))
	}
	for _, key := range *used {
		if key != "/keys/app.pub" {
			t.Fatalf("verified with %q: a watch with its own key fell back to another key", key)
		}
	}
}

// The default path is unchanged: a watch without a key verifies with the fleet
// admission, and the factory is never asked for a key.
func TestCatalogWatchWithoutAKeyUsesTheFleetAdmission(t *testing.T) {
	used := &[]string{}
	asked := 0
	d := newDeclaredWatch(t, keyedAdmission{key: "/keys/fleet.pub", signer: "/keys/fleet.pub", used: used},
		WithWatchKeyAdmission(func(path string) deploy.Admission {
			asked++
			return keyedAdmission{key: path, signer: "/keys/fleet.pub", used: used}
		}))
	d.allowDeclare()
	if out := d.tick(t); out.Err != nil || len(d.target.applied) != 1 {
		t.Fatalf("fleet-signed declaration was not admitted: %+v", out)
	}
	if asked != 0 || strings.Join(*used, ",") != "/keys/fleet.pub" {
		t.Fatalf("factory asked %d times, verified with %q; want the fleet key alone", asked, *used)
	}
}

// One watch's key never admits another watch's image. Each watch gets an
// admission for its own key, and a watch without one gets the fleet admission.
func TestWatchKeysDoNotCrossWatches(t *testing.T) {
	used := &[]string{}
	const signer = "/keys/a.pub" // the image watch "a" publishes
	fleet := keyedAdmission{key: "/keys/fleet.pub", signer: signer, used: used}
	w, err := NewWatcher(t.Context(), nil, t.TempDir(), nil,
		WithDeclarationAdmission(fleet),
		WithWatchKeyAdmission(func(path string) deploy.Admission { return keyedAdmission{key: path, signer: signer, used: used} }))
	mustWatch(t, err)
	a := &watched{spec: RepoSpec{Name: "a", AdmissionKeyFile: "/keys/a.pub"}}
	b := &watched{spec: RepoSpec{Name: "b", AdmissionKeyFile: "/keys/b.pub"}}
	c := &watched{spec: RepoSpec{Name: "c"}}

	for _, tt := range []struct {
		watch    *watched
		admitted bool
		key      string
	}{{a, true, "/keys/a.pub"}, {b, false, "/keys/b.pub"}, {c, false, "/keys/fleet.pub"}} {
		*used = nil
		admission := w.admissionFor(tt.watch)
		_, err := admission.Admit(t.Context(), "registry.example.test/a@sha256:"+strings.Repeat("1", 64), provenance.SourceRevision{})
		_, _, builtErr := admission.AdmitBuilt(t.Context(), "registry.example.test/a@sha256:"+strings.Repeat("1", 64), "https://example.test/a")
		if (err == nil) != tt.admitted || (builtErr == nil) != tt.admitted {
			t.Errorf("watch %s: Admit = %v, AdmitBuilt = %v; admitted want %v", tt.watch.spec.Name, err, builtErr, tt.admitted)
		}
		if strings.Join(*used, ",") != tt.key+","+tt.key {
			t.Errorf("watch %s verified with %q, want %s alone", tt.watch.spec.Name, *used, tt.key)
		}
	}
	// A batch member is a copy of its watch, so it carries the same key.
	member := *a
	member.spec.Ref.Path = ".rollops/v1/other.json"
	*used = nil
	if _, err := w.admissionFor(&member).Admit(t.Context(), "x", provenance.SourceRevision{}); err != nil || strings.Join(*used, ",") != "/keys/a.pub" {
		t.Fatalf("batch member: %v, verified with %q; want the watch key", err, *used)
	}
}

// A watch that names a key on a daemon with no way to verify with it refuses
// its declarations rather than verifying them with the fleet key.
func TestCatalogWatchKeyWithoutKeyedAdmissionFailsClosed(t *testing.T) {
	used := &[]string{}
	d := newDeclaredWatch(t, keyedAdmission{key: "/keys/fleet.pub", signer: "/keys/fleet.pub", used: used})
	d.w.repos[0].spec.AdmissionKeyFile = "/keys/app.pub"
	d.allowDeclare()
	out := d.tick(t)
	if out.Err == nil || !errors.Is(out.Err, deploy.ErrDeclarationRefused) || !strings.Contains(out.Err.Error(), "admission key") {
		t.Fatalf("outcome error = %v, want a refusal naming the admission key", out.Err)
	}
	if len(*used) != 0 || d.releases(t) != 0 || len(d.target.applied) != 0 {
		t.Fatalf("verified with %q, releases %d, applies %d; want nothing", *used, d.releases(t), len(d.target.applied))
	}
}

// A repository cannot choose its own key: a declaration that carries one is
// refused as unknown content, whatever the field is called.
func TestDeclarationCannotCarryAnAdmissionKey(t *testing.T) {
	dir := t.TempDir()
	for _, field := range []string{
		`"admissionKeyFile":"/keys/mine.pub"`,
		`"admissionKey":"-----BEGIN PUBLIC KEY-----"`,
		`"release":{"version":"1.0.0","admissionKeyFile":"/keys/mine.pub"}`,
	} {
		path := "decl.json"
		content := `{"apiVersion":"rollops.klarlabs.de/v1","kind":"DesiredRelease","releaseId":"rel_01a24b08-ef86-75c6-8137-00b49ee94249",` + field + `}`
		if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadDesiredRelease(dir, path); err == nil || !strings.Contains(err.Error(), "invalid DesiredRelease JSON") {
			t.Errorf("declaration with %s: err = %v, want it refused", field, err)
		}
	}
}
