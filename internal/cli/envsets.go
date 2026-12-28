package cli

import (
	"context"
	"net/http"

	"github.com/cargoforge/cli/internal/api"
)

// The variables a project's new previews or sandboxes get, instead of its
// own (`env --for preview`, backend app/services/variable_sets.py, flag
// variable_sets). Names only, like the project's own.
type variableSet struct {
	Environment string `json:"environment"`
	Inherits    bool   `json:"inherits"`
	Variables   []struct {
		Key       string `json:"key"`
		UpdatedAt string `json:"updated_at"`
	} `json:"variables"`
	FromProduction []string `json:"from_production"`
}

// variableSet lists the set at base, or turns production's variables on or
// off for it.
func (a *App) variableSet(ctx context.Context, client *api.Client, base, name, verb string, args []string, asJSON bool) error {
	var set variableSet
	if verb == "inherit" {
		if len(args) != 1 || (args[0] != "on" && args[0] != "off") {
			return usagef("say on or off: cargoforge env inherit off --for %s", name)
		}
		body := map[string]bool{"inherits": args[0] == "on"}
		if err := client.Do(ctx, http.MethodPatch, base, body, &set, nil); err != nil {
			return err
		}
	} else if err := client.Get(ctx, base, &set); err != nil {
		return err
	}
	if asJSON {
		return a.printJSON(set)
	}
	for _, v := range set.Variables {
		a.printf("%s\n", v.Key)
	}
	for _, key := range set.FromProduction {
		a.printf("%-32s from production\n", key)
	}
	switch {
	case !set.Inherits:
		a.printf("(A new %s gets only the variables set for it, none of production's.)\n", name)
	case len(set.Variables)+len(set.FromProduction) == 0:
		a.printf("No environment variables. Set one with `cargoforge env set --for %s KEY=VALUE`.\n", name)
	}
	return nil
}
