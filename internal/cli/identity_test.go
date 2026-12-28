package cli

import (
	"strings"
	"testing"
)

func TestIdentityShowsWhatToTrust(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{workloadIdentityFlag: true}, "early_access": false,
	})
	f.json("GET /projects/"+projectID+"/identity", 200, map[string]any{
		"project_id": "p1", "issuer": "https://api.example.com/identity",
		"subject_prefix": "project:p1:production:", "preview_subject_prefix": "project:p1:preview:",
		"services": []any{map[string]any{
			"service": "web", "subject": "project:p1:production:web", "audience": "sts.amazonaws.com",
			"aws_role": "arn:aws:iam::123456789012:role/app",
		}},
	})
	r := testApp(t, dir, "", "identity")
	out := r.out.String()
	if r.code != 0 || !strings.Contains(out, "project:p1:production:web") || !strings.Contains(out, "role/app") {
		t.Fatalf("exit %d: %s%s", r.code, out, r.err.String())
	}
	r = testApp(t, dir, "", "identity", "--aws-policy", "web", "--aws-account", "123456789012")
	for _, want := range []string{
		`"arn:aws:iam::123456789012:oidc-provider/api.example.com/identity"`,
		`"api.example.com/identity:sub": "project:p1:production:web"`,
		`"api.example.com/identity:aud": "sts.amazonaws.com"`,
	} {
		if r.code != 0 || !strings.Contains(r.out.String(), want) {
			t.Errorf("no %s in the policy: %s%s", want, r.out.String(), r.err.String())
		}
	}
	if r = testApp(t, dir, "", "identity", "--aws-policy", "web"); r.code == 0 {
		t.Error("a policy without an account was printed")
	}
}
