package cli

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func signedBuildsOn(f *fakeAPI) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{signedBuildsFlag: true}, "early_access": false,
	})
}

// signedRecord is a build record as the API signs it, and its public key.
func signedRecord(t *testing.T, imageID string) (map[string]any, string) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	id := sha256.Sum256(der)
	payload, _ := json.Marshal(map[string]any{
		"subject": []any{map[string]any{"name": "web", "digest": map[string]string{"sha256": strings.Repeat("a", 64)}}},
		"predicate": map[string]any{"buildDefinition": map[string]any{
			"externalParameters": map[string]string{"source": "https://github.com/acme/shop.git", "ref": strings.Repeat("b", 40)},
			"internalParameters": map[string]string{"service": "web", "dockerfile": "Dockerfile"},
		}},
	})
	kind := "application/vnd.in-toto+json"
	message := fmt.Sprintf("DSSEv1 %d %s %d %s", len(kind), kind, len(payload), payload)
	return map[string]any{
		"service": "web", "image_id": imageID, "has_sbom": false, "sbom_error": "it failed",
		"envelope": map[string]any{
			"payloadType": kind, "payload": base64.StdEncoding.EncodeToString(payload),
			"signatures": []any{map[string]string{
				"keyid": hex.EncodeToString(id[:])[:32],
				"sig":   base64.StdEncoding.EncodeToString(ed25519.Sign(private, []byte(message))),
			}},
		},
	}, string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func TestProvenanceVerifiesTheRecordHere(t *testing.T) {
	good := "sha256:" + strings.Repeat("a", 64)
	for name, c := range map[string]struct {
		image, wantErr string
		otherKey       bool
	}{
		"good":          {image: good},
		"another key":   {image: good, otherKey: true, wantErr: "no signature by a key you trust"},
		"another image": {image: "sha256:" + strings.Repeat("c", 64), wantErr: "about another image"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeAPI(t)
			signedIn(t, f)
			dir := t.TempDir()
			linked(t, dir)
			signedBuildsOn(f)
			f.project()
			record, key := signedRecord(t, c.image)
			if c.otherKey {
				_, key = signedRecord(t, c.image)
			}
			f.json("GET /projects/"+projectID+"/deployments", 200, []any{map[string]any{"id": "d1", "version": 4, "desired_state": "running"}})
			f.json("GET /projects/"+projectID+"/deployments/d1/provenance", 200, map[string]any{"version": 4, "records": []any{record}})
			if err := os.WriteFile(filepath.Join(dir, "cf.pub"), []byte(key), 0o644); err != nil {
				t.Fatal(err)
			}
			r := testApp(t, dir, "", "provenance", "--verify", "--key", "cf.pub")
			if c.wantErr == "" {
				if r.code != 0 || !strings.Contains(r.out.String(), "Signature:  good") || !strings.Contains(r.out.String(), "shop.git at bbbbbbbbbbbb") {
					t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
				}
			} else if r.code == 0 || !strings.Contains(r.err.String(), c.wantErr) {
				t.Fatalf("exit %d: %s", r.code, r.err.String())
			}
		})
	}
}

func TestImageSigningKeepsWhatItDoesntChange(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	signedBuildsOn(f)
	f.project()
	path := "/projects/" + projectID + "/image-signing"
	held := map[string]any{"require": false, "seal": true, "trusted": []string{"docker.io/library/redis"}, "keys": []string{"PEM"}}
	f.json("GET "+path, 200, held)
	f.json("PUT "+path, 200, held)
	r := testApp(t, dir, "", "image-signing", "set", "--require", "on", "--trust", "postgres", "--untrust", "redis")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	got := f.body("PUT " + path)
	if fmt.Sprint(got["require"], got["seal"], got["trusted"], got["keys"]) != "true true [postgres] [PEM]" {
		t.Errorf("sent %v", got)
	}
	for _, bad := range [][]string{{"set"}, {"--require", "on"}, {"set", "--require", "maybe"}, {"set", "--untrust", "nope"}} {
		if r := testApp(t, dir, "", append([]string{"image-signing"}, bad...)...); r.code == 0 {
			t.Errorf("image-signing %v was accepted", bad)
		}
	}
}
