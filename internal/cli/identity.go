package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/cargoforge/cli/internal/api"
)

// `identity` (docs-site run/workload-identity.md): what to trust at a cloud
// provider so services sign in to it without a stored key.
const workloadIdentityFlag = "workload_identity"

type serviceIdentity struct {
	Service        string  `json:"service"`
	Subject        string  `json:"subject"`
	Audience       string  `json:"audience"`
	AwsRole        *string `json:"aws_role"`
	GoogleProvider *string `json:"google_provider"`
	GoogleAccount  *string `json:"google_service_account"`
}

type projectIdentity struct {
	ProjectID     string            `json:"project_id"`
	Issuer        string            `json:"issuer"`
	Prefix        string            `json:"subject_prefix"`
	PreviewPrefix string            `json:"preview_subject_prefix"`
	TokenFile     string            `json:"token_file"`
	Services      []serviceIdentity `json:"services"`
}

func (a *App) identity(ctx context.Context, args []string) error {
	usage := "identity [--aws-policy SERVICE --aws-account ID] [--project NAME] [--json]"
	fs := a.flags(usage, "identity")
	projectName := projectFlag(fs, "project name or id")
	policy := fs.String("aws-policy", "", "print the trust policy for an AWS role that only this `service` may assume")
	account := fs.String("aws-account", "", "with --aws-policy: your 12-digit AWS account `id`")
	asJSON := a.jsonFlag(fs, "print it as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 || (*policy == "") != (*account == "") {
		return errors.New("usage: cargoforge " + usage)
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, workloadIdentityFlag, "`identity`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	var got projectIdentity
	path := "/projects/" + api.Escape(project.ID) + "/identity"
	if err := client.Get(ctx, path, &got); err != nil {
		return err
	}
	if *policy != "" {
		return a.printJSON(awsTrustPolicy(got, *policy, *account))
	}
	if *asJSON {
		return a.printJSON(got)
	}
	fmt.Fprintf(a.Out, "Issuer:   %s\n", got.Issuer)
	fmt.Fprintf(a.Out, "Subject:  %sSERVICE\n", got.Prefix)
	if got.PreviewPrefix != got.Prefix {
		fmt.Fprintf(a.Out, "Previews: %sSERVICE\n", got.PreviewPrefix)
	}
	if len(got.Services) == 0 {
		fmt.Fprintln(a.Out, "\nNo service in the live version asks for a token. Add x-cargoforge.identity to one.")
		return nil
	}
	for _, s := range got.Services {
		fmt.Fprintf(a.Out, "\n%s\n  Subject:  %s\n  Audience: %s\n", s.Service, s.Subject, s.Audience)
		if s.AwsRole != nil {
			fmt.Fprintf(a.Out, "  AWS role: %s\n", *s.AwsRole)
		}
		if s.GoogleAccount != nil {
			fmt.Fprintf(a.Out, "  Google service account: %s\n", *s.GoogleAccount)
		}
	}
	return nil
}

// awsTrustPolicy lets one service, and nothing else on the same issuer,
// assume the role: every CargoForge customer's tokens have that issuer.
func awsTrustPolicy(got projectIdentity, service, account string) map[string]any {
	issuer := strings.TrimPrefix(got.Issuer, "https://")
	return map[string]any{
		"Version": "2012-10-17",
		"Statement": []any{map[string]any{
			"Effect":    "Allow",
			"Principal": map[string]string{"Federated": "arn:aws:iam::" + account + ":oidc-provider/" + issuer},
			"Action":    "sts:AssumeRoleWithWebIdentity",
			"Condition": map[string]any{"StringEquals": map[string]string{
				issuer + ":aud": "sts.amazonaws.com",
				issuer + ":sub": got.Prefix + service,
			}},
		}},
	}
}
