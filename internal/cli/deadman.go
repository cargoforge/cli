package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// The dead-man switch for encrypted projects (docs: encrypted volumes): if
// nobody checks in within the interval, the project is locked, and only its
// passphrase or recovery key opens it again. `dead-man check-in` is meant
// for a cron job or a login script as much as for a person.

// encryptionStatus is GET /projects/{id}/encryption.
type encryptionStatus struct {
	Encrypted     bool       `json:"encrypted"`
	IsLocked      bool       `json:"is_locked"`
	LockedReason  *string    `json:"encryption_locked_reason"`
	IntervalHours *int       `json:"dead_man_interval_hours"`
	CheckedInAt   *time.Time `json:"dead_man_checked_in_at"`
	Deadline      *time.Time `json:"dead_man_deadline"`
}

func (a *App) deadMan(ctx context.Context, args []string) error {
	usage := "dead-man [status | check-in | on INTERVAL | off] [--project NAME] [--json]\n\n" +
		"  INTERVAL is how long it waits for a check-in, from 24h to 90d (like 7d or 36h)."
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		args = append([]string{"status"}, args...)
	}
	sub, rest := args[0], args[1:]
	var interval string
	if sub == "on" {
		if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
			return errors.New("say how long it waits for a check-in, like `cargoforge dead-man on 7d`")
		}
		interval, rest = rest[0], rest[1:]
	}
	fs := a.flags(usage, "dead-man")
	projectName := fs.String("project", "", "project name or id")
	asJSON := fs.Bool("json", false, "print the switch's state as JSON")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/encryption"
	var st encryptionStatus
	switch sub {
	case "status":
		err = client.Get(ctx, base, &st)
	case "check-in", "checkin":
		err = client.Post(ctx, base+"/check-in", nil, &st)
	case "on":
		hours, perr := parseInterval(interval)
		if perr != nil {
			return perr
		}
		err = client.Do(ctx, http.MethodPut, base+"/settings", map[string]any{"dead_man_interval_hours": hours}, &st, nil)
	case "off":
		err = client.Do(ctx, http.MethodPut, base+"/settings", map[string]any{"dead_man_interval_hours": nil}, &st, nil)
	default:
		return fmt.Errorf("unknown dead-man command %q: use status, check-in, on INTERVAL or off", sub)
	}
	if err != nil {
		return deadManError(err, project.Name)
	}
	if *asJSON {
		return a.printJSON(st)
	}
	if !st.Encrypted {
		a.printf("%s isn't encrypted, so it has no dead-man switch.\n", project.Name)
		return nil
	}
	switch {
	case st.IntervalHours == nil:
		a.printf("%s: dead-man switch off.\n", project.Name)
	case st.IsLocked:
		a.printf("%s: dead-man switch on (every %s). The project is locked: its clock starts again when you unlock it.\n",
			project.Name, hoursText(*st.IntervalHours))
	case st.Deadline != nil:
		a.printf("%s: dead-man switch on (every %s). Locks %s unless someone checks in.\n",
			project.Name, hoursText(*st.IntervalHours), deadlineText(*st.Deadline))
	}
	if sub == "on" {
		a.printf("If nobody checks in in time, it's stopped and its volumes are closed. Only its passphrase\n" +
			"or recovery key opens it again, and nobody at CargoForge can: keep one of them safe.\n")
	}
	return nil
}

// parseInterval reads "7d", "36h" or "90d" as whole hours.
func parseInterval(value string) (int, error) {
	bad := fmt.Errorf("%q isn't an interval: use something like 7d or 36h, from 24h to 90d", value)
	var hours float64
	if days, ok := strings.CutSuffix(value, "d"); ok {
		n, err := strconv.ParseFloat(days, 64)
		if err != nil {
			return 0, bad
		}
		hours = n * 24
	} else {
		d, err := time.ParseDuration(value)
		if err != nil {
			return 0, bad
		}
		hours = d.Hours()
	}
	if hours != float64(int(hours)) {
		return 0, fmt.Errorf("%q isn't a whole number of hours", value)
	}
	if hours < 24 || hours > 90*24 {
		return 0, fmt.Errorf("%q is out of range: the interval is from 24h to 90d", value)
	}
	return int(hours), nil
}

func hoursText(hours int) string {
	if hours%24 == 0 {
		if hours == 24 {
			return "1 day"
		}
		return fmt.Sprintf("%d days", hours/24)
	}
	return fmt.Sprintf("%d hours", hours)
}

func deadlineText(at time.Time) string {
	left := time.Until(at)
	if left < time.Minute {
		return "any moment now"
	}
	return fmt.Sprintf("in %s (%s)", left.Round(time.Minute).String(), at.Local().Format("Mon 2 Jan 15:04"))
}

func deadManError(err error, name string) error {
	switch {
	case api.IsCode(err, "not_encrypted"):
		return fmt.Errorf("%s isn't encrypted: the dead-man switch is only for encrypted projects", name)
	case api.IsCode(err, "not_enabled"):
		return fmt.Errorf("%s's dead-man switch is off; turn it on with `cargoforge dead-man on 7d`", name)
	}
	return err
}
