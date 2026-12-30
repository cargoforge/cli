package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/cargoforge/cli/internal/api"
)

// `provenance` and `image-signing` (docs-site run/build-provenance.md): the
// signed record of what the platform built, and which images a project may
// run. Behind the signed_builds flag.
const signedBuildsFlag = "signed_builds"

// A package list is at most a few megabytes.
const maxSbomBytes = 64 << 20

type dsseEnvelope struct {
	PayloadType string `json:"payloadType"`
	Payload     string `json:"payload"`
	Signatures  []struct {
		KeyID string `json:"keyid"`
		Sig   string `json:"sig"`
	} `json:"signatures"`
}

type buildRecord struct {
	Service      string       `json:"service"`
	ImageID      string       `json:"image_id"`
	BuiltAt      string       `json:"built_at"`
	Envelope     dsseEnvelope `json:"envelope"`
	PackageCount *int         `json:"package_count"`
	HasSbom      bool         `json:"has_sbom"`
	SbomError    *string      `json:"sbom_error"`
	SealedSeq    *int64       `json:"sealed_seq"`
}

type provenanceRead struct {
	DeploymentID string            `json:"deployment_id"`
	Version      int               `json:"version"`
	Records      []buildRecord     `json:"records"`
	Checked      map[string]string `json:"checked"`
}

type buildStatement struct {
	Subject []struct {
		Digest map[string]string `json:"digest"`
	} `json:"subject"`
	Predicate struct {
		BuildDefinition struct {
			External struct {
				Source string `json:"source"`
				Ref    string `json:"ref"`
			} `json:"externalParameters"`
			Internal struct {
				Service    string `json:"service"`
				Dockerfile string `json:"dockerfile"`
				BaseImage  string `json:"baseImage"`
			} `json:"internalParameters"`
		} `json:"buildDefinition"`
		RunDetails struct {
			Byproducts []struct {
				Digest map[string]string `json:"digest"`
			} `json:"byproducts"`
		} `json:"runDetails"`
	} `json:"predicate"`
}

func (r buildRecord) statement() (buildStatement, error) {
	var s buildStatement
	payload, err := base64.StdEncoding.DecodeString(r.Envelope.Payload)
	if err == nil {
		err = json.Unmarshal(payload, &s)
	}
	if err != nil {
		return s, fmt.Errorf("the build record of %s can't be read: %w", r.Service, err)
	}
	return s, nil
}

func (a *App) provenance(ctx context.Context, args []string) error {
	usage := "provenance [VERSION] [--verify [--key FILE]] [--sbom SERVICE [-o FILE]] [--project NAME] [--json]"
	fs := a.flags(usage, "provenance")
	projectName := projectFlag(fs, "project name or id")
	verify := fs.Bool("verify", false, "check each record's signature here, on this computer")
	keyFile := fs.String("key", "", "with --verify: a `file` with CargoForge's public key you saved earlier (default: ask the API)")
	sbom := fs.String("sbom", "", "print this `service`'s package list, a CycloneDX document")
	output := fs.String("o", "", "with --sbom: write it to this `file`")
	asJSON := a.jsonFlag(fs, "print the records as JSON")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true, "p": true, "key": true, "sbom": true, "o": true})); err != nil {
		return err
	}
	if fs.NArg() > 1 || (*output != "" && *sbom == "") || (*keyFile != "" && !*verify) {
		return errors.New("usage: cargoforge " + usage)
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, signedBuildsFlag, "`provenance`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	deployment, err := deploymentAt(ctx, client, project, fs.Arg(0))
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/deployments/" + api.Escape(deployment.ID)
	if *sbom != "" {
		data, err := fetchSbom(ctx, client, base, *sbom)
		if err != nil {
			return err
		}
		if *output == "" {
			// The SBOM is the document: with --json, finish adds none.
			a.printedJSON = true
			_, err = a.Out.Write(data)
			return err
		}
		out := *output
		if !filepath.IsAbs(out) {
			out = filepath.Join(a.Dir, out)
		}
		if err := os.WriteFile(out, data, 0o644); err != nil {
			return err
		}
		a.printf("Saved %s.\n", relTo(a.Dir, out))
		return nil
	}
	var got provenanceRead
	if err := client.Get(ctx, base+"/provenance", &got); err != nil {
		return err
	}
	if *verify {
		if len(got.Records) == 0 {
			return fmt.Errorf("v%d has no build records to check", got.Version)
		}
		keys, err := a.buildKeys(ctx, client, *keyFile)
		if err != nil {
			return err
		}
		for _, r := range got.Records {
			if err := a.verifyRecord(ctx, client, base, r, keys); err != nil {
				return err
			}
		}
	}
	if *asJSON {
		return a.printJSON(got)
	}
	return a.printProvenance(got, *verify)
}

func (a *App) printProvenance(got provenanceRead, verified bool) error {
	if len(got.Records) == 0 {
		a.printf("v%d has no build records: nothing in it was built here, or it was built before they were kept.\n", got.Version)
	}
	for _, r := range got.Records {
		s, err := r.statement()
		if err != nil {
			return err
		}
		from := s.Predicate.BuildDefinition.External.Source
		if ref := s.Predicate.BuildDefinition.External.Ref; ref != "" {
			from += " at " + shortRef(ref)
		}
		a.printf("%s (v%d)\n", r.Service, got.Version)
		a.printf("  Image:      %s\n", r.ImageID)
		a.printf("  Source:     %s\n", from)
		a.printf("  Dockerfile: %s\n", s.Predicate.BuildDefinition.Internal.Dockerfile)
		if base := s.Predicate.BuildDefinition.Internal.BaseImage; base != "" {
			a.printf("  Base image: %s\n", base)
		}
		switch {
		case r.PackageCount != nil:
			a.printf("  Packages:   %d\n", *r.PackageCount)
		case r.SbomError != nil:
			a.printf("  Packages:   not listed (%s)\n", *r.SbomError)
		}
		if r.SealedSeq != nil {
			a.printf("  Sealed:     transparency log entry %d\n", *r.SealedSeq)
		}
		if verified {
			a.printf("  Signature:  good\n")
		}
	}
	for _, service := range slices.Sorted(mapKeys(got.Checked)) {
		if state := got.Checked[service]; state != "built" {
			a.printf("%s: image allowed because it's %s\n", service, state)
		}
	}
	return nil
}

func mapKeys(m map[string]string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func shortRef(ref string) string {
	if len(ref) > 12 {
		return ref[:12]
	}
	return ref
}

// deploymentAt: "" is the live version, "3" or "v3" that one.
func deploymentAt(ctx context.Context, client *api.Client, project *api.Project, version string) (*api.Deployment, error) {
	if version == "" {
		return currentDeployment(ctx, client, project)
	}
	n, err := versionArg(version)
	if err != nil {
		return nil, err
	}
	list, err := listDeployments(ctx, client, project)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].Version == n {
			return &list[i], nil
		}
	}
	return nil, fmt.Errorf("%s has no v%d", project.Name, n)
}

func fetchSbom(ctx context.Context, client *api.Client, base, service string) ([]byte, error) {
	resp, err := client.Stream(ctx, base+"/sbom?service="+api.Escape(service))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, maxSbomBytes))
}

// buildKeys: {key id: key}, from the API or a file with one or more PEM keys.
func (a *App) buildKeys(ctx context.Context, client *api.Client, file string) (map[string]ed25519.PublicKey, error) {
	var text []byte
	if file != "" {
		if !filepath.IsAbs(file) {
			file = filepath.Join(a.Dir, file)
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		text = data
	} else {
		var got struct {
			Keys []struct {
				PEM string `json:"public_key_pem"`
			} `json:"keys"`
		}
		if err := client.Get(ctx, "/build-keys", &got); err != nil {
			return nil, err
		}
		for _, k := range got.Keys {
			text = append(text, k.PEM...)
		}
	}
	keys := map[string]ed25519.PublicKey{}
	for {
		var block *pem.Block
		block, text = pem.Decode(text)
		if block == nil {
			break
		}
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("that isn't a public key: %w", err)
		}
		if key, ok := parsed.(ed25519.PublicKey); ok {
			sum := sha256.Sum256(block.Bytes)
			keys[hex.EncodeToString(sum[:])[:32]] = key
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("no Ed25519 public key found to check the records with")
	}
	return keys, nil
}

// verifyRecord checks the signature, that it's about this image, and that
// the package list the API serves is the one that was signed.
func (a *App) verifyRecord(ctx context.Context, client *api.Client, base string, r buildRecord, keys map[string]ed25519.PublicKey) error {
	bad := func(why string) error {
		return fmt.Errorf("the build record of %s doesn't check out: %s", r.Service, why)
	}
	payload, err := base64.StdEncoding.DecodeString(r.Envelope.Payload)
	if err != nil {
		return bad("its payload isn't base64")
	}
	kind := r.Envelope.PayloadType
	message := append([]byte(fmt.Sprintf("DSSEv1 %d %s %d ", len(kind), kind, len(payload))), payload...)
	good := false
	for _, s := range r.Envelope.Signatures {
		sig, err := base64.StdEncoding.DecodeString(s.Sig)
		if key, ok := keys[s.KeyID]; ok && err == nil && ed25519.Verify(key, message, sig) {
			good = true
		}
	}
	if !good {
		return bad("no signature by a key you trust")
	}
	st, err := r.statement()
	if err != nil {
		return err
	}
	if len(st.Subject) != 1 || "sha256:"+st.Subject[0].Digest["sha256"] != r.ImageID ||
		st.Predicate.BuildDefinition.Internal.Service != r.Service {
		return bad("it's about another image")
	}
	if !r.HasSbom {
		return nil
	}
	data, err := fetchSbom(ctx, client, base, r.Service)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	for _, b := range st.Predicate.RunDetails.Byproducts {
		if b.Digest["sha256"] == hex.EncodeToString(sum[:]) {
			return nil
		}
	}
	return bad("its package list was changed after it was signed")
}

type imageSigning struct {
	Require    bool     `json:"require"`
	Seal       bool     `json:"seal"`
	Trusted    []string `json:"trusted"`
	Keys       []string `json:"keys"`
	FromParent bool     `json:"from_parent"`
}

func (a *App) imageSigning(ctx context.Context, args []string) error {
	usage := "image-signing [show] [--json] | image-signing set [--require on|off] [--seal on|off] " +
		"[--trust IMAGE] [--untrust IMAGE] [--key FILE] [--no-keys]"
	sub := "show"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	fs := a.flags(usage, "image-signing")
	projectName := projectFlag(fs, "project name or id")
	require := fs.String("require", "", "`on` refuses images that are neither built here, signed nor trusted")
	seal := fs.String("seal", "", "`on` puts each build record's hash in the public transparency log")
	noKeys := fs.Bool("no-keys", false, "remove the keys saved before (then add any --key)")
	var trust, untrust, keyFiles stringList
	fs.Var(&trust, "trust", "run this `image` without a signature, like postgres or ghcr.io/acme/*; repeat for more")
	fs.Var(&untrust, "untrust", "stop trusting this `image`; repeat for more")
	fs.Var(&keyFiles, "key", "a `file` with a public key images are signed with (cosign.pub); repeat for more")
	asJSON := a.jsonFlag(fs, "print the setting as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	changes := *require != "" || *seal != "" || *noKeys || len(trust)+len(untrust)+len(keyFiles) > 0
	if fs.NArg() != 0 || (sub != "show" && sub != "set") || changes != (sub == "set") ||
		!onOff(*require) || !onOff(*seal) {
		return errors.New("usage: cargoforge " + usage)
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, signedBuildsFlag, "`image-signing`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	path := "/projects/" + api.Escape(project.ID) + "/image-signing"
	var got imageSigning
	if err := client.Get(ctx, path, &got); err != nil {
		return err
	}
	if sub == "set" {
		if *require != "" {
			got.Require = *require == "on"
		}
		if *seal != "" {
			got.Seal = *seal == "on"
		}
		if *noKeys {
			got.Keys = nil
		}
		for _, file := range keyFiles {
			if !filepath.IsAbs(file) {
				file = filepath.Join(a.Dir, file)
			}
			data, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			got.Keys = append(got.Keys, string(data))
		}
		for _, name := range untrust {
			n := len(got.Trusted)
			got.Trusted = slices.DeleteFunc(got.Trusted, func(t string) bool { return sameImage(t, name) })
			if len(got.Trusted) == n {
				return fmt.Errorf("%s isn't one of the trusted images", name)
			}
		}
		body := map[string]any{
			"require": got.Require, "seal": got.Seal,
			"trusted": append([]string{}, append(got.Trusted, trust...)...),
			"keys":    append([]string{}, got.Keys...),
		}
		if err := client.Do(ctx, http.MethodPut, path, body, &got, nil); err != nil {
			return err
		}
	}
	if *asJSON {
		return a.printJSON(got)
	}
	if got.Require {
		a.printf("%s only runs images that CargoForge built, that are signed with one of its keys, or that it trusts.\n", project.Name)
	} else {
		a.printf("%s runs any image, signed or not.\n", project.Name)
	}
	a.printf("Keys: %d\n", len(got.Keys))
	if len(got.Trusted) > 0 {
		a.printf("Trusted without a signature: %s\n", strings.Join(got.Trusted, ", "))
	}
	if got.Seal {
		a.printf("Each build record's hash goes in the public transparency log.\n")
	}
	if got.FromParent {
		a.printf("This is a preview, so the setting is its project's.\n")
	}
	return nil
}

func onOff(v string) bool { return v == "" || v == "on" || v == "off" }

// sameImage: "postgres" is the API's "docker.io/library/postgres".
func sameImage(full, written string) bool {
	return full == written || full == "docker.io/"+written || full == "docker.io/library/"+written
}
