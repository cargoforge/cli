package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/cargoforge/cli/internal/api"
)

// The holding page an encrypted project's visitors see while it's locked
// (docs: encrypted volumes). Behind the locked_page feature flag.

const lockedPageFlag = "locked_page"

type lockedPageStatus struct {
	Encrypted bool    `json:"encrypted"`
	IsLocked  bool    `json:"is_locked"`
	Title     *string `json:"locked_page_title"`
	Message   *string `json:"locked_page_message"`
	Link      *string `json:"locked_page_link"`
}

func (a *App) lockedPage(ctx context.Context, args []string) error {
	usage := "locked-page [show | set [--title T] [--message M | --message-file FILE] [--link URL] | clear] [--project NAME] [--json]\n\n" +
		"  What visitors see while an encrypted project is locked. Left empty, the page says\n" +
		"  only \"Temporarily unavailable\", never why. An empty value (--title \"\") clears one."
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		args = append([]string{"show"}, args...)
	}
	sub := args[0]
	fs := a.flags(usage, "locked-page")
	projectName := projectFlag(fs, "project name or id")
	asJSON := fs.Bool("json", false, "print the page's settings as JSON")
	title := fs.String("title", "", "with set: the page's heading (up to 80 characters)")
	message := fs.String("message", "", "with set: the text under it (up to 1000 characters)")
	messageFile := fs.String("message-file", "", "with set: read the message from this file")
	link := fs.String("link", "", "with set: one https:// link shown under the message")
	valued := map[string]bool{"project": true, "p": true, "title": true, "message": true, "message-file": true, "link": true}
	if err := fs.Parse(interspersed(args[1:], valued)); err != nil {
		return err
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, lockedPageFlag, "`cargoforge locked-page`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/encryption"
	var st lockedPageStatus
	switch sub {
	case "show", "status":
		err = client.Get(ctx, base, &st)
	case "set", "clear":
		body := map[string]any{}
		if sub == "clear" {
			body = map[string]any{"locked_page_title": "", "locked_page_message": "", "locked_page_link": ""}
		} else {
			if given["message"] && given["message-file"] {
				return errors.New("give --message or --message-file, not both")
			}
			if given["title"] {
				body["locked_page_title"] = *title
			}
			if given["message"] {
				body["locked_page_message"] = *message
			}
			if given["message-file"] {
				data, ferr := os.ReadFile(*messageFile)
				if ferr != nil {
					return ferr
				}
				body["locked_page_message"] = string(data)
			}
			if given["link"] {
				body["locked_page_link"] = *link
			}
			if len(body) == 0 {
				return errors.New("say what to set: --title, --message, --message-file or --link")
			}
		}
		err = client.Do(ctx, http.MethodPut, base+"/settings", body, &st, nil)
	default:
		return fmt.Errorf("unknown locked-page command %q: use show, set or clear", sub)
	}
	if err != nil {
		var apiErr *api.Error
		if errors.As(err, &apiErr) && apiErr.Code == "not_encrypted" {
			return fmt.Errorf("%s isn't encrypted, so it's never locked", project.Name)
		}
		return err
	}
	if *asJSON {
		return a.printJSON(st)
	}
	if !st.Encrypted {
		a.printf("%s isn't encrypted, so it's never locked.\n", project.Name)
		return nil
	}
	state := "While it's locked"
	if st.IsLocked {
		state = "It's locked now"
	}
	a.printf("%s: %s, visitors see:\n\n", project.Name, state)
	a.printf("  %s\n", orDefault(st.Title, "Temporarily unavailable"))
	for _, line := range strings.Split(orDefault(st.Message, "This site is temporarily unavailable. Please check back later."), "\n") {
		a.printf("  %s\n", line)
	}
	if st.Link != nil && *st.Link != "" {
		a.printf("  %s\n", *st.Link)
	}
	return nil
}

func orDefault(value *string, fallback string) string {
	if value == nil || *value == "" {
		return fallback
	}
	return *value
}
