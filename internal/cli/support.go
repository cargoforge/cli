package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// support --------------------------------------------------------------------
//
// Support tickets (docs/support.md), the same ones as the dashboard's Support
// page and the same /support API: open one (optionally about a project, with
// attachments), list them, read one, write back, close it. Behind the
// cli_support_tickets feature flag. A ticket is named by its id or the first
// characters of it, as `support ls` shows them.

const supportFlag = "cli_support_tickets"

type supportAttachment struct {
	ID          string `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	SizeBytes   int64  `json:"size_bytes"`
}

type supportMessage struct {
	ID          string              `json:"id"`
	FromStaff   bool                `json:"from_staff"`
	Author      string              `json:"author"`
	Body        string              `json:"body"`
	CreatedAt   time.Time           `json:"created_at"`
	Attachments []supportAttachment `json:"attachments"`
	ViaEmail    bool                `json:"via_email"`
}

type supportTicket struct {
	ID            string           `json:"id"`
	Subject       string           `json:"subject"`
	Status        string           `json:"status"`
	Category      string           `json:"category"`
	Topic         *string          `json:"topic"`
	ProjectID     *string          `json:"project_id"`
	ProjectName   *string          `json:"project_name"`
	CreatedAt     time.Time        `json:"created_at"`
	LastMessageAt time.Time        `json:"last_message_at"`
	ClosedAt      *time.Time       `json:"closed_at"`
	Messages      []supportMessage `json:"messages,omitempty"`
}

// supportTopics mirrors TICKET_TOPICS in backend app/models/support.py.
var supportTopics = map[string][]string{
	"technical": {},
	"billing":   {"cancellations", "invoices", "spend_cap", "other"},
	"other":     {"bug_report", "feature_request", "referrals", "api", "other"},
}

var supportLabels = map[string]string{
	"technical": "Technical", "billing": "Billing", "other": "Other",
	"cancellations": "Cancellations", "invoices": "Invoices", "spend_cap": "Spend cap increase",
	"bug_report": "Bug report", "feature_request": "Feature request", "referrals": "Referrals",
	"api": "API",
}

// about is how the dashboard names what a ticket is about:
// "Technical · shop", "Billing · Invoices", "Other · Bug report · shop".
func (t *supportTicket) about() string {
	parts := []string{supportLabels[t.Category]}
	if parts[0] == "" {
		parts[0] = t.Category
	}
	if t.Topic != nil && *t.Topic != "" {
		label := supportLabels[*t.Topic]
		if label == "" || *t.Topic == "other" {
			label = "Other"
		}
		parts = append(parts, label)
	}
	if t.ProjectName != nil && *t.ProjectName != "" {
		parts = append(parts, *t.ProjectName)
	}
	return strings.Join(parts, " · ")
}

func supportStatusText(status string) string {
	switch status {
	case "open":
		return "waiting on support"
	case "waiting":
		return "waiting on you"
	case "closed":
		return "closed"
	}
	return status
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// supportCategory works out the category from --category and --topic: a
// topic that belongs to one category (invoices, bug_report...) implies it,
// a project alone means technical, and nothing at all is technical too.
func supportCategory(category, topic string, hasProject bool) (string, string, error) {
	category = strings.ToLower(strings.TrimSpace(category))
	topic = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(topic)), "-", "_")
	if topic == "spend_cap_increase" {
		topic = "spend_cap"
	}
	if category != "" {
		if _, ok := supportTopics[category]; !ok {
			return "", "", fmt.Errorf("--category is technical, billing or other, not %q", category)
		}
	}
	if topic != "" && category == "" {
		var owners []string
		for c, topics := range supportTopics {
			for _, t := range topics {
				if t == topic {
					owners = append(owners, c)
				}
			}
		}
		switch len(owners) {
		case 0:
			return "", "", fmt.Errorf("unknown --topic %q; %s", topic, supportTopicHelp())
		case 1:
			category = owners[0]
		default:
			return "", "", fmt.Errorf("--topic %s needs --category billing or --category other", topic)
		}
	}
	if category == "" {
		category = "technical"
	}
	topics := supportTopics[category]
	if category == "technical" {
		if topic != "" {
			return "", "", errors.New("a technical ticket has no --topic: name the project with --project instead")
		}
		return category, "", nil
	}
	if topic == "" {
		return "", "", fmt.Errorf("a %s ticket needs --topic: %s", category, strings.Join(topics, ", "))
	}
	if !contains(topics, topic) {
		return "", "", fmt.Errorf("--topic for %s is one of %s", category, strings.Join(topics, ", "))
	}
	if hasProject && topic != "bug_report" {
		return "", "", errors.New("--project goes with a technical ticket or a bug report")
	}
	return category, topic, nil
}

func supportTopicHelp() string {
	return "billing: " + strings.Join(supportTopics["billing"], ", ") +
		"; other: " + strings.Join(supportTopics["other"], ", ")
}

// readMessage is --message, --message-file (- for standard input), or,
// at a terminal with neither, what's typed until Ctrl-D.
func (a *App) readMessage(fs *flag.FlagSet, message, messageFile string) (string, error) {
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	given["message"] = given["message"] || given["m"]
	if given["message"] && given["message-file"] {
		return "", errors.New("give --message or --message-file, not both")
	}
	var text string
	switch {
	case given["message"]:
		text = message
	case given["message-file"] && messageFile == "-":
		data, err := io.ReadAll(a.in)
		if err != nil {
			return "", err
		}
		text = string(data)
	case given["message-file"]:
		data, err := os.ReadFile(messageFile)
		if err != nil {
			return "", err
		}
		text = string(data)
	case a.Interactive:
		fmt.Fprintln(a.Out, "Write your message, then press Ctrl-D on an empty line (Ctrl-Z then Enter on Windows):")
		data, err := io.ReadAll(a.in)
		if err != nil {
			return "", err
		}
		text = string(data)
	default:
		return "", errors.New("give the message with --message TEXT or --message-file FILE (- reads standard input)")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("the message is empty")
	}
	return text, nil
}

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// findTicket reads a ticket by its id, or by the first characters of it.
func findTicket(ctx context.Context, client *api.Client, ref string) (*supportTicket, error) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	if ref == "" {
		return nil, errors.New("name the ticket: its id, or its first characters from `cargoforge support ls`")
	}
	if !uuidPattern.MatchString(ref) {
		var list []supportTicket
		if err := client.Get(ctx, "/support/tickets", &list); err != nil {
			return nil, err
		}
		var match []string
		for _, t := range list {
			if strings.HasPrefix(t.ID, ref) {
				match = append(match, t.ID)
			}
		}
		switch len(match) {
		case 0:
			return nil, fmt.Errorf("no ticket %q (see `cargoforge support ls`)", ref)
		case 1:
			ref = match[0]
		default:
			return nil, fmt.Errorf("%q matches %d tickets: give more of its id", ref, len(match))
		}
	}
	var t supportTicket
	if err := client.Get(ctx, "/support/tickets/"+api.Escape(ref), &t); err != nil {
		return nil, err
	}
	return &t, nil
}

func (a *App) support(ctx context.Context, args []string) error {
	usage := "support [ls [--all]] | support open --subject TEXT [--message TEXT | --message-file FILE]\n" +
		"         [--project NAME | --topic TOPIC [--category billing|other]] [--attach FILE]...\n" +
		"       | support show TICKET | support reply TICKET [--message TEXT | --message-file FILE] [--attach FILE]...\n" +
		"       | support close TICKET\n\n" +
		"TICKET is a ticket's id, or its first characters as `support ls` shows them.\n" +
		"Topics: " + supportTopicHelp() + ".\n" +
		"Attachments: up to 5 per message, 10 MB each (images, PDF, text, logs, JSON, YAML, HAR, zip)."
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		args = append([]string{"ls"}, args...)
	}
	fs := a.flags(usage, "support")
	projectName := projectFlag(fs, "with open: the project the ticket is about (technical, or a bug report)")
	subject := fs.String("subject", "", "with open: the ticket's subject")
	message := fs.String("message", "", "with open or reply: the message")
	fs.StringVar(message, "m", "", "same as --message")
	messageFile := fs.String("message-file", "", "with open or reply: read the message from this file (- for standard input)")
	category := fs.String("category", "", "with open: technical (the default), billing or other")
	topic := fs.String("topic", "", "with open: what a billing or other ticket is about (see Topics)")
	var attach multiFlag
	fs.Var(&attach, "attach", "with open or reply: attach this file (repeat for more)")
	all := fs.Bool("all", false, "with ls: closed tickets too")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	valued := map[string]bool{
		"project": true, "p": true, "subject": true, "message": true, "m": true,
		"message-file": true, "category": true, "topic": true, "attach": true,
	}
	if err := fs.Parse(interspersed(args[1:], valued)); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, supportFlag, "`cargoforge support`"); err != nil {
		return err
	}

	switch args[0] {
	case "ls", "list":
		var list []supportTicket
		if err := client.Get(ctx, "/support/tickets", &list); err != nil {
			return err
		}
		shown := list[:0]
		for _, t := range list {
			if *all || t.Status != "closed" {
				shown = append(shown, t)
			}
		}
		if *asJSON {
			if shown == nil {
				shown = []supportTicket{}
			}
			return a.printJSON(shown)
		}
		if len(shown) == 0 {
			if len(list) > 0 {
				a.printf("No open tickets (%d closed: `cargoforge support ls --all`).\n", len(list))
			} else {
				a.printf("No tickets. Open one with `cargoforge support open --subject \"...\"`.\n")
			}
			return nil
		}
		// Waiting on you first, then by last message, newest first.
		sort.SliceStable(shown, func(i, j int) bool {
			return shown[i].Status == "waiting" && shown[j].Status != "waiting"
		})
		for _, t := range shown {
			a.printf("%s  %-18s  %s  %s (%s)\n", shortID(t.ID), supportStatusText(t.Status),
				t.LastMessageAt.Local().Format("2 Jan 15:04"), t.Subject, t.about())
		}
		a.printf("\nRead one with `cargoforge support show TICKET`.\n")
		return nil

	case "open", "new":
		if fs.NArg() != 0 {
			return errors.New("usage: cargoforge support open --subject TEXT [--message TEXT] (put the subject in quotes)")
		}
		cat, top, err := supportCategory(*category, *topic, *projectName != "")
		if err != nil {
			return err
		}
		subj := strings.TrimSpace(*subject)
		if subj == "" && a.Interactive {
			subj = a.readLine("Subject: ")
		}
		if subj == "" {
			return errors.New("give the ticket a subject with --subject TEXT")
		}
		var projectID string
		if *projectName != "" {
			project, err := findProject(ctx, client, *projectName)
			if err != nil {
				return err
			}
			if project == nil {
				return fmt.Errorf("no project %q (see `cargoforge projects`)", *projectName)
			}
			projectID = project.ID
		}
		body, err := a.readMessage(fs, *message, *messageFile)
		if err != nil {
			return err
		}
		// Bug reports ask where it happened; say which CLI sent it.
		body += "\n\n--\nSent with " + api.UserAgent()
		fields := []api.FormField{{Name: "subject", Value: subj}, {Name: "body", Value: body}, {Name: "category", Value: cat}}
		if top != "" {
			fields = append(fields, api.FormField{Name: "topic", Value: top})
		}
		if projectID != "" {
			fields = append(fields, api.FormField{Name: "project_id", Value: projectID})
		}
		var t supportTicket
		if err := client.PostForm(ctx, "/support/tickets", fields, "files", attach, &t); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(t)
		}
		a.printf("Opened ticket %s: %s (%s).\n", shortID(t.ID), t.Subject, t.about())
		a.printf("We'll email you when support answers. Read it with `cargoforge support show %s`.\n", shortID(t.ID))
		return nil

	case "show", "read":
		if fs.NArg() != 1 {
			return errors.New("usage: cargoforge support show TICKET")
		}
		t, err := findTicket(ctx, client, fs.Arg(0))
		if err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(t)
		}
		a.printTicket(t)
		return nil

	case "reply":
		if fs.NArg() != 1 {
			return errors.New("usage: cargoforge support reply TICKET [--message TEXT | --message-file FILE] [--attach FILE]...")
		}
		t, err := findTicket(ctx, client, fs.Arg(0))
		if err != nil {
			return err
		}
		body, err := a.readMessage(fs, *message, *messageFile)
		if err != nil {
			return err
		}
		var updated supportTicket
		path := "/support/tickets/" + api.Escape(t.ID) + "/messages"
		if err := client.PostForm(ctx, path, []api.FormField{{Name: "body", Value: body}}, "files", attach, &updated); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(updated)
		}
		if t.Status == "closed" {
			a.printf("Sent, and ticket %s is open again.\n", shortID(t.ID))
		} else {
			a.printf("Sent to support on ticket %s.\n", shortID(t.ID))
		}
		return nil

	case "close":
		if fs.NArg() != 1 {
			return errors.New("usage: cargoforge support close TICKET")
		}
		t, err := findTicket(ctx, client, fs.Arg(0))
		if err != nil {
			return err
		}
		var updated supportTicket
		if err := client.Post(ctx, "/support/tickets/"+api.Escape(t.ID)+"/close", nil, &updated); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(updated)
		}
		a.printf("Closed ticket %s. Writing to it again (`support reply`) opens it again.\n", shortID(t.ID))
		return nil
	}
	return fmt.Errorf("unknown subcommand %q: ls, open, show, reply or close", args[0])
}

func (a *App) printTicket(t *supportTicket) {
	a.printf("%s (%s)\n", t.Subject, t.about())
	a.printf("Ticket %s, %s, opened %s\n", t.ID, supportStatusText(t.Status), t.CreatedAt.Local().Format("2 Jan 2006 15:04"))
	for _, m := range t.Messages {
		via := ""
		if m.ViaEmail {
			via = ", by email"
		}
		a.printf("\n--- %s, %s%s\n%s\n", m.Author, m.CreatedAt.Local().Format("2 Jan 15:04"), via, strings.TrimRight(m.Body, "\n"))
		for _, f := range m.Attachments {
			a.printf("  [attached: %s, %s]\n", f.Filename, humanBytes(f.SizeBytes))
		}
	}
	switch t.Status {
	case "closed":
		a.printf("\nClosed. `cargoforge support reply %s` opens it again.\n", shortID(t.ID))
	default:
		a.printf("\nWrite back with `cargoforge support reply %s`. Attachments open from the dashboard's Support page.\n", shortID(t.ID))
	}
}

// multiFlag is a flag that can be given more than once (--attach a --attach b).
type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }
