package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
	"github.com/cargoforge/cli/internal/config"
)

// `cargoforge __complete WORD... CURRENT` is what the completion scripts
// call on every Tab: the words typed so far after `cargoforge`, the last one
// being the word under the cursor (empty after a space). It prints one
// candidate per line ("value", or "value<Tab>description"), then a last line
// that says whether the shell should offer file names too (":files") or not
// (":none").
//
// Values that live on CargoForge (projects, services, versions, env var
// names, cron jobs, allowed hosts) come from the control-plane API, read
// only: list endpoints that answer from the database and never reach a
// server's agent. A Tab must never hang or print an error, so every call
// shares one short deadline, answers are cached for a minute, an older
// answer is used when the API is slow or unreachable, and any failure just
// means fewer candidates.

const (
	completeTimeout  = 1200 * time.Millisecond // all API calls of one Tab together
	completeFresh    = 60 * time.Second        // a cached answer is used without asking again
	completeStaleMax = 24 * time.Hour          // a cached answer is the fallback when the API doesn't answer
)

// What a position (an argument or a flag's value) holds.
type valueKind int

const (
	kNone valueKind = iota
	kBool           // a flag without a value
	kFree           // a value nothing can suggest
	kFile
	kDir
	kProject
	kSandbox
	kService  // the current deployment's services
	kEndpoint // the services that publish a port (open)
	kVersion
	kEnvKey
	kCronJob
	kEgressHost
	kDomain // the project's custom domains
	kOnOff
	kEngine
	kTTL
)

type cmdSpec struct {
	flags map[string]valueKind
	subs  []string // the first argument is one of these (see subcommands)
	// args is what the n-th argument after the subcommand (if any) holds.
	args func(sub string, n int) valueKind
}

func projectFlags(extra map[string]valueKind) map[string]valueKind {
	m := map[string]valueKind{"project": kProject, "p": kProject}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func first(kind valueKind) func(string, int) valueKind {
	return func(_ string, n int) valueKind {
		if n == 0 {
			return kind
		}
		return kNone
	}
}

// completionSpecs is what can follow each command.
func completionSpecs() map[string]cmdSpec {
	specs := commandSpecs()
	for name, spec := range specs {
		if spec.flags == nil {
			spec.flags = map[string]valueKind{}
		}
		spec.flags["no-progress"] = kBool // on every command
		specs[name] = spec
	}
	return specs
}

func commandSpecs() map[string]cmdSpec {
	return map[string]cmdSpec{
		"login":         {flags: map[string]valueKind{"api-url": kFree, "no-browser": kBool}},
		"whoami":        {flags: map[string]valueKind{"json": kBool}},
		"version":       {flags: map[string]valueKind{"json": kBool}},
		"up":            {flags: projectFlags(map[string]valueKind{"f": kFile, "detach": kBool, "json": kBool, "yes": kBool, "ttl": kTTL, "region": kFree, "stateless": kBool, "template": kFree})},
		"templates":     {flags: map[string]valueKind{"json": kBool}},
		"validate":      {flags: projectFlags(map[string]valueKind{"f": kFile, "scan": kBool, "json": kBool})},
		"plan":          {flags: projectFlags(map[string]valueKind{"f": kFile, "json": kBool})},
		"status":        {flags: projectFlags(map[string]valueKind{"json": kBool})},
		"logs":          {flags: projectFlags(map[string]valueKind{"f": kBool, "tail": kFree, "search": kFree, "since": kFree, "until": kFree, "limit": kFree, "json": kBool}), args: first(kService)},
		"metrics":       {flags: projectFlags(map[string]valueKind{"since": kFree, "json": kBool}), args: first(kService)},
		"scale":         {flags: projectFlags(map[string]valueKind{"min": kFree, "max": kFree, "cpu": kFree, "memory": kFree, "requests": kFree, "off": kBool, "json": kBool}), args: first(kService)},
		"rollout":       {flags: projectFlags(map[string]valueKind{"steps": kFree, "minutes": kFree, "max-errors": kFree, "max-slowdown": kFree, "json": kBool}), subs: subcommands["rollout"]},
		"alerts":        {flags: projectFlags(map[string]valueKind{"above": kFree, "below": kFree, "service": kService, "over": kFree, "no-email": kBool, "json": kBool}), subs: subcommands["alerts"]},
		"settings":      {flags: projectFlags(map[string]valueKind{"json": kBool}), subs: subcommands["settings"]},
		"modules":       {flags: map[string]valueKind{"definition": kBool, "json": kBool}, subs: subcommands["modules"]},
		"members":       {flags: projectFlags(map[string]valueKind{"json": kBool}), subs: subcommands["members"]},
		"events":        {flags: projectFlags(map[string]valueKind{"since": kFree, "until": kFree, "csv": kBool, "json": kBool})},
		"log-settings":  {flags: projectFlags(map[string]valueKind{"days": kFree, "json": kBool}), subs: subcommands["log-settings"]},
		"second-region": {flags: projectFlags(map[string]valueKind{"json": kBool}), subs: subcommands["second-region"]},
		"telemetry":     {flags: projectFlags(map[string]valueKind{"service": kService, "since": kFree, "only": kFree, "header": kFree, "json": kBool}), subs: subcommands["telemetry"]},
		"traces":        {flags: projectFlags(map[string]valueKind{"service": kService, "name": kFree, "errors": kBool, "slower": kFree, "since": kFree, "until": kFree, "limit": kFree, "json": kBool})},
		"log-drains":    {flags: projectFlags(map[string]valueKind{"format": kFree, "header": kFree, "json": kBool}), subs: subcommands["log-drains"]},
		"shell":         {flags: projectFlags(map[string]valueKind{"root": kBool, "failed": kBool}), args: first(kService)},
		"exec": {flags: projectFlags(map[string]valueKind{"timeout": kFree, "json": kBool}), args: func(_ string, n int) valueKind {
			if n == 0 {
				return kService
			}
			return kFile // the command and its arguments
		}},
		"extend":      {flags: map[string]valueKind{"project": kSandbox, "p": kSandbox, "json": kBool}, args: first(kTTL)},
		"end":         {flags: map[string]valueKind{"project": kSandbox, "p": kSandbox, "yes": kBool, "json": kBool}},
		"open":        {flags: projectFlags(map[string]valueKind{"json": kBool}), args: first(kEndpoint)},
		"restart":     {flags: projectFlags(map[string]valueKind{"json": kBool})},
		"stop":        {flags: projectFlags(map[string]valueKind{"json": kBool})},
		"start":       {flags: projectFlags(map[string]valueKind{"json": kBool})},
		"deployments": {flags: projectFlags(map[string]valueKind{"json": kBool, "n": kFree})},
		"rollback":    {flags: projectFlags(map[string]valueKind{"detach": kBool, "json": kBool}), args: first(kVersion)},
		"promote":     {flags: projectFlags(map[string]valueKind{"detach": kBool, "from": kProject, "json": kBool})},
		"diff":        {flags: projectFlags(map[string]valueKind{"against": kVersion, "json": kBool, "local": kBool, "f": kFile, "engine": kEngine}), args: first(kVersion)},
		"ports":       {flags: projectFlags(map[string]valueKind{"json": kBool})},
		"timeline":    {flags: projectFlags(map[string]valueKind{"attempt": kFree, "runs": kBool, "layers": kBool, "json": kBool})},
		"redeploy":    {flags: projectFlags(map[string]valueKind{"detach": kBool, "json": kBool})},
		"move": {flags: map[string]valueKind{"name": kFree, "region": kFree, "skip": kFree, "ssh-port": kFree,
			"plan": kBool, "stop": kBool, "yes": kBool, "here": kBool}},
		"fork": {flags: projectFlags(map[string]valueKind{"ttl": kTTL, "detach": kBool, "json": kBool})},
		"snapshot": {flags: projectFlags(map[string]valueKind{"json": kBool, "name": kFree, "count": kFree,
			"ttl": kTTL, "prefix": kFree}), subs: subcommands["snapshot"]},
		"projects":   {flags: map[string]valueKind{"json": kBool}, args: first(kProject)},
		"link":       {flags: map[string]valueKind{"create": kBool, "region": kFree, "stateless": kBool, "json": kBool}, args: first(kProject)},
		"regions":    {flags: map[string]valueKind{"json": kBool}},
		"servers":    {flags: map[string]valueKind{"json": kBool}},
		"update":     {flags: map[string]valueKind{"check": kBool, "json": kBool}},
		"completion": {subs: subcommands["completion"]},
		"test": {flags: projectFlags(map[string]valueKind{"f": kFile, "repo": kBool, "ref": kFree, "service": kService,
			"junit": kFree, "timeout": kFree, "keep": kFree, "json": kBool})},
		"ci": {flags: projectFlags(map[string]valueKind{"github": kFree, "gitlab": kFree, "ref": kFree, "environment": kFree,
			"json": kBool}), subs: []string{"trust"}},
		"env": {flags: projectFlags(map[string]valueKind{"json": kBool, "for": kFree}), subs: subcommands["env"],
			args: func(sub string, _ int) valueKind {
				if sub == "set" || sub == "unset" || sub == "rm" {
					return kEnvKey
				}
				return kNone
			}},
		"costs": {flags: projectFlags(map[string]valueKind{"json": kBool})},
		"spend-caps": {flags: projectFlags(map[string]valueKind{"json": kBool, "cap": kFree, "preview": kFree, "branch": kFree, "run": kFree}),
			subs: subcommands["spend-caps"]},
		"provenance": {flags: projectFlags(map[string]valueKind{"verify": kBool, "key": kFile, "sbom": kService,
			"o": kFile, "json": kBool}), args: first(kVersion)},
		"identity": {flags: projectFlags(map[string]valueKind{"aws-policy": kService, "aws-account": kFree, "json": kBool})},
		"image-signing": {flags: projectFlags(map[string]valueKind{"require": kFree, "seal": kFree, "trust": kFree,
			"untrust": kFree, "key": kFile, "no-keys": kBool, "json": kBool}), subs: subcommands["image-signing"]},
		"scan-gate": {flags: projectFlags(map[string]valueKind{"json": kBool}), subs: subcommands["scan-gate"]},
		"preview-data": {flags: projectFlags(map[string]valueKind{"json": kBool, "copy": kOnOff, "mask": kFree,
			"seed": kFree, "max-age": kFree, "wait": kBool}), subs: subcommands["preview-data"]},
		"connect": {flags: projectFlags(map[string]valueKind{"json": kBool, "code": kFree}), args: first(kService)},
		"links":   {flags: projectFlags(map[string]valueKind{"json": kBool, "port": kFree, "name": kFree}), subs: subcommands["links"]},
		"egress": {flags: projectFlags(map[string]valueKind{"json": kBool, "yes": kBool}), subs: subcommands["egress"],
			args: func(sub string, _ int) valueKind {
				if sub == "disallow" || sub == "rm" || sub == "remove" {
					return kEgressHost
				}
				return kNone
			}},
		"cron": {flags: projectFlags(map[string]valueKind{
			"json": kBool, "image": kFree, "schedule": kFree, "command": kFree, "timezone": kFree,
			"cpu": kFree, "memory": kFree, "timeout": kFree, "env": kFree, "in-project": kBool, "region": kFree,
			"artifact": kFree, "o": kFile,
		}), subs: subcommands["cron"], args: func(sub string, n int) valueKind {
			if sub != "ls" && sub != "list" && sub != "create" && n == 0 {
				return kCronJob
			}
			return kNone
		}},
		"run": {flags: projectFlags(map[string]valueKind{"timeout": kFree, "artifact": kFree, "o": kFile, "detach": kBool, "d": kBool, "json": kBool}), args: func(_ string, n int) valueKind {
			if n == 0 {
				return kService
			}
			return kFile // the command and its arguments
		}},
		"runs": {flags: projectFlags(map[string]valueKind{"json": kBool, "o": kFile}), subs: subcommands["runs"]},
		"pipeline": {flags: projectFlags(map[string]valueKind{"json": kBool, "f": kFile, "o": kFile, "no-files": kBool, "detach": kBool}),
			subs: subcommands["pipeline"]},
		"runner": {flags: map[string]valueKind{"json": kBool, "label": kFree, "jobs": kFree, "allow-builds": kBool, "once": kBool, "token-file": kFile},
			subs: subcommands["runner"]},
		"dead-man": {flags: projectFlags(map[string]valueKind{"json": kBool}), subs: subcommands["dead-man"]},
		"locked-page": {flags: projectFlags(map[string]valueKind{"json": kBool, "title": kFree, "message": kFree, "message-file": kFile, "link": kFree}),
			subs: subcommands["locked-page"]},
		"webhooks": {flags: projectFlags(map[string]valueKind{"json": kBool, "events": kFree, "description": kFree, "limit": kFree}),
			subs: subcommands["webhooks"]},
		"child-keys": {flags: map[string]valueKind{"json": kBool, "scope": kFree, "expires": kFree, "spend-limit": kFree,
			"max-containers": kFree, "max-sandboxes": kFree, "project": kProject},
			subs: subcommands["child-keys"]},
		"environment": {flags: projectFlags(map[string]valueKind{"json": kBool, "name": kFree, "ttl": kFree, "m": kFree,
			"rm": kFree, "no-redeploy": kBool, "title": kFree, "body": kFree, "ready": kBool, "method": kFree, "delete-branch": kBool}),
			subs: subcommands["environment"],
			args: func(sub string, n int) valueKind {
				if sub == "commit" && n > 0 {
					return kFile
				}
				return kFree
			}},
		"domains": {flags: projectFlags(map[string]valueKind{"json": kBool, "service": kService, "yes": kBool}),
			subs: subcommands["domains"],
			args: func(sub string, n int) valueKind {
				switch {
				case (sub == "rm" || sub == "edge") && n == 0:
					return kDomain
				case sub == "edge" && n == 1:
					return kOnOff
				}
				return kNone
			}},
		"support": {flags: projectFlags(map[string]valueKind{
			"json": kBool, "all": kBool, "subject": kFree, "message": kFree, "m": kFree,
			"message-file": kFile, "category": kFree, "topic": kFree, "attach": kFile,
		}), subs: subcommands["support"]},
		"backups": {flags: projectFlags(map[string]valueKind{
			"json": kBool, "detach": kBool, "wait": kBool, "o": kFile,
		}), subs: subcommands["backups"]},
		"keep":    {flags: projectFlags(map[string]valueKind{"json": kBool})},
		"restore": {flags: projectFlags(map[string]valueKind{"json": kBool})},
		"dev": {
			flags: map[string]valueKind{
				"f": kFile, "engine": kEngine, "fresh": kBool, "dir": kDir, "detach": kBool, "no-watch": kBool,
				"volumes": kBool, "follow": kBool, "F": kBool, "tail": kFree, "timestamps": kBool, "root": kBool,
				"new": kBool, "no-stream": kBool, "cpus": kFree, "memory": kFree,
				"remote": kBool, "project": kProject, "no-logs": kBool, "open-outbound": kBool,
			},
			subs: subcommands["dev"],
			args: func(sub string, n int) valueKind {
				switch sub {
				case "runtime":
					return kNone // its own words are below
				case "logs", "stats", "shell", "exec", "restart", "build", "cron":
					return kFree // local services: not on CargoForge
				}
				return kNone
			},
		},
	}
}

// The words that follow a subcommand of their own.
var subSubcommands = map[string][]string{
	"dev runtime": {"status", "stop", "delete", "resize"},
	"dev env":     {"pull"},
}

type candidate struct{ value, desc string }

type completer struct {
	a      *App
	ctx    context.Context
	client *api.Client
	signed bool
	apiURL string
	token  string

	project  string // --project/-p as typed
	projects []api.Project
	gotProjs bool
	flagOn   *bool
}

// enabled: the account has the cli_api_completion feature flag on. Until
// it does, completion stays with the words the CLI knows by itself.
func (c *completer) enabled() bool {
	if c.flagOn == nil {
		var flags struct {
			Flags map[string]bool `json:"flags"`
		}
		on := c.fetch("/feature-flags", &flags) && flags.Flags["cli_api_completion"]
		c.flagOn = &on
	}
	return *c.flagOn
}

func (a *App) complete(args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), completeTimeoutFromEnv())
	defer cancel()
	c := &completer{a: a, ctx: ctx}
	if apiURL, token, err := config.Resolve(); err == nil && token != "" {
		c.signed, c.apiURL, c.token = true, apiURL, token
		c.client = api.New(apiURL, token)
	}
	cands, files := c.candidates(args)
	for _, cand := range cands {
		if cand.desc != "" {
			a.printf("%s\t%s\n", cand.value, oneLine(cand.desc))
		} else {
			a.printf("%s\n", cand.value)
		}
	}
	if files {
		a.printf(":files\n")
	} else {
		a.printf(":none\n")
	}
	return nil
}

func completeTimeoutFromEnv() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("CARGOFORGE_COMPLETE_TIMEOUT")); err == nil && d > 0 {
		return d
	}
	return completeTimeout
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// candidates are the completions for the last word of args, and whether file
// names fit there too.
func (c *completer) candidates(args []string) ([]candidate, bool) {
	if len(args) == 0 {
		args = []string{""}
	}
	words, cur := args[:len(args)-1], args[len(args)-1]
	if len(words) == 0 {
		var out []candidate
		for _, cmd := range commands() {
			out = append(out, candidate{cmd.name, cmd.summary})
		}
		return filter(out, cur), false
	}
	spec, ok := completionSpecs()[words[0]]
	if !ok {
		return nil, true
	}

	// Walk what's typed: flags (and the values they take), the subcommand,
	// then the arguments.
	var positional []string
	var pending valueKind // the previous word was a flag that takes a value
	flagsDone := false
	for _, w := range words[1:] {
		if pending != kNone {
			if pending == kProject || pending == kSandbox {
				c.project = w
			}
			pending = kNone
			continue
		}
		if !flagsDone && w == "--" {
			flagsDone = true
			continue
		}
		if !flagsDone && strings.HasPrefix(w, "-") && w != "-" {
			name, value, hasValue := strings.Cut(strings.TrimLeft(w, "-"), "=")
			kind := spec.flags[name]
			if kind == kProject || kind == kSandbox {
				if hasValue {
					c.project = value
				}
			}
			if !hasValue && kind != kBool && kind != kNone {
				pending = kind
			}
			continue
		}
		positional = append(positional, w)
	}

	if pending != kNone {
		return c.values(pending, cur, "")
	}
	if !flagsDone && strings.HasPrefix(cur, "-") {
		if name, value, hasValue := strings.Cut(strings.TrimLeft(cur, "-"), "="); hasValue {
			dashes := cur[:len(cur)-len(strings.TrimLeft(cur, "-"))]
			return c.values(spec.flags[name], value, dashes+name+"=")
		}
		var out []candidate
		for _, name := range sortedKeys(spec.flags) {
			if name == "p" {
				out = append(out, candidate{"-p", "same as --project"})
				continue
			}
			dashes := "--"
			if len(name) == 1 {
				dashes = "-"
			}
			out = append(out, candidate{dashes + name, ""})
		}
		return filter(out, cur), false
	}

	sub := ""
	if len(spec.subs) > 0 {
		if len(positional) == 0 {
			out := words2cands(spec.subs)
			if words[0] == "dev" {
				// `dev PROJECT` runs a copy of a project that's on CargoForge.
				projects, _ := c.values(kProject, cur, "")
				out = append(filter(out, cur), projects...)
				return out, true
			}
			return filter(out, cur), false
		}
		sub, positional = positional[0], positional[1:]
		if more, ok := subSubcommands[words[0]+" "+sub]; ok && len(positional) == 0 {
			return filter(words2cands(more), cur), false
		}
	}
	if spec.args == nil {
		return nil, false
	}
	return c.values(spec.args(sub, len(positional)), cur, "")
}

func words2cands(words []string) []candidate {
	out := make([]candidate, 0, len(words))
	for _, w := range words {
		out = append(out, candidate{value: w})
	}
	return out
}

// filter keeps the candidates that start with prefix (ignoring case only
// when nothing matches exactly).
func filter(cands []candidate, prefix string) []candidate {
	var out []candidate
	for _, c := range cands {
		if strings.HasPrefix(c.value, prefix) {
			out = append(out, c)
		}
	}
	if len(out) == 0 && prefix != "" {
		lower := strings.ToLower(prefix)
		for _, c := range cands {
			if strings.HasPrefix(strings.ToLower(c.value), lower) {
				out = append(out, c)
			}
		}
	}
	return out
}

func withPrefix(cands []candidate, prefix string) []candidate {
	if prefix == "" {
		return cands
	}
	for i := range cands {
		cands[i].value = prefix + cands[i].value
	}
	return cands
}

// values are the candidates of one kind that start with cur, each with
// prefix in front (for --flag=value). The bool: offer file names too.
func (c *completer) values(kind valueKind, cur, prefix string) ([]candidate, bool) {
	var out []candidate
	switch kind {
	case kFile, kDir, kFree:
		return nil, kind != kFree
	case kEngine:
		out = words2cands([]string{"docker", "podman", "nerdctl", "builtin"})
	case kTTL:
		out = words2cands([]string{"15m", "30m", "1h"})
	case kOnOff:
		out = words2cands([]string{"on", "off"})
	case kProject, kSandbox:
		for _, p := range c.projectList() {
			if kind == kSandbox && p.ExpiresAt == nil {
				continue
			}
			desc := p.Status
			if p.ExpiresAt != nil {
				desc += ", sandbox"
			}
			out = append(out, candidate{p.Name, desc})
		}
	case kService:
		if p := c.currentProject(); p != nil {
			if d := c.currentDeployment(p); d != nil {
				var compose api.ComposeRead
				path := fmt.Sprintf("/projects/%s/deployments/%s/compose", api.Escape(p.ID), api.Escape(d.ID))
				if c.get(path, &compose) && compose.ProcessedSpec != nil {
					for _, s := range compose.ProcessedSpec.Services {
						out = append(out, candidate{value: s.Name})
					}
				}
			}
		}
	case kEndpoint:
		if p := c.currentProject(); p != nil {
			var endpoints []api.Endpoint
			if c.get("/projects/"+api.Escape(p.ID)+"/endpoints", &endpoints) {
				var names []string
				for _, e := range endpoints {
					names = append(names, e.ServiceName)
				}
				out = words2cands(dedupe(names))
			}
		}
	case kVersion:
		if p := c.currentProject(); p != nil {
			var list []api.Deployment
			if c.get("/projects/"+api.Escape(p.ID)+"/deployments", &list) {
				current := ""
				for _, d := range list {
					if d.DesiredState != "deleted" {
						if current == "" {
							current = d.ID
						}
						if d.ID == current || !d.CanRollBack {
							continue
						}
						desc := describe(d)
						if !d.CreatedAt.IsZero() {
							desc = d.CreatedAt.Local().Format("2 Jan 15:04") + ", " + desc
						}
						out = append(out, candidate{strconv.Itoa(d.Version), desc})
					}
				}
			}
		}
	case kEnvKey:
		if p := c.currentProject(); p != nil {
			var vars []api.EnvVar
			if c.get("/projects/"+api.Escape(p.ID)+"/env-vars", &vars) {
				for _, v := range vars {
					out = append(out, candidate{value: v.Key})
				}
			}
		}
	case kCronJob:
		var jobs []api.CronJob
		if c.get("/cron-jobs", &jobs) {
			for _, j := range jobs {
				desc := j.Schedule
				if j.ProjectName != nil {
					desc += ", " + *j.ProjectName
				}
				out = append(out, candidate{j.Name, desc})
			}
		}
	case kDomain:
		if p := c.currentProject(); p != nil {
			var list []customDomain
			if c.get("/projects/"+api.Escape(p.ID)+"/custom-domains", &list) {
				for _, d := range list {
					out = append(out, candidate{d.Hostname, d.ServiceName})
				}
			}
		}
	case kEgressHost:
		if p := c.currentProject(); p != nil {
			var state egressState
			if c.get("/projects/"+api.Escape(p.ID)+"/egress", &state) {
				out = words2cands(state.AllowedHosts)
			}
		}
	default:
		return nil, false
	}
	return withPrefix(filter(out, cur), prefix), false
}

func (c *completer) projectList() []api.Project {
	if !c.gotProjs {
		c.gotProjs = true
		var list []api.Project
		if c.get("/projects", &list) {
			c.projects = list
		}
	}
	return c.projects
}

// currentProject is the project the command would act on, worked out as
// resolveProject does but without changing anything: --project, then
// CARGOFORGE_PROJECT, then the folder's sandbox, then the folder's link.
func (c *completer) currentProject() *api.Project {
	if !c.signed {
		return nil
	}
	want := c.project
	if want == "" {
		want = os.Getenv("CARGOFORGE_PROJECT")
	}
	list := c.projectList()
	byID := func(id string) *api.Project {
		for i := range list {
			if list[i].ID == id {
				return &list[i]
			}
		}
		return nil
	}
	if want != "" {
		if p := byID(want); p != nil {
			return p
		}
		for i := range list {
			if strings.EqualFold(list[i].Name, want) {
				return &list[i]
			}
		}
		return nil
	}
	if link, _ := sandboxLink(c.a.Dir); link != nil {
		if p := byID(link.ProjectID); p != nil && p.ExpiresAt != nil {
			return p
		}
	}
	if link, _ := readLink(c.a.Dir); link != nil {
		if p := byID(link.ProjectID); p != nil {
			return p
		}
		// Not in the list (it couldn't be read): the link alone will do.
		if list == nil {
			return &api.Project{ID: link.ProjectID, Name: link.Name}
		}
	}
	return nil
}

func (c *completer) currentDeployment(p *api.Project) *api.Deployment {
	var list []api.Deployment
	if !c.get("/projects/"+api.Escape(p.ID)+"/deployments", &list) {
		return nil
	}
	for i := range list {
		if list[i].DesiredState != "deleted" {
			return &list[i]
		}
	}
	return nil
}

// get reads path into out: from the cache while it's fresh, else from the
// API, else from an older cached answer. False when there's nothing.
func (c *completer) get(path string, out any) bool {
	return c.signed && c.enabled() && c.fetch(path, out)
}

func (c *completer) fetch(path string, out any) bool {
	if !c.signed {
		return false
	}
	file := c.cacheFile(path)
	var cached []byte
	if file != "" {
		if info, err := os.Stat(file); err == nil && time.Since(info.ModTime()) < completeStaleMax {
			cached, _ = os.ReadFile(file)
			if time.Since(info.ModTime()) < completeFresh && json.Unmarshal(cached, out) == nil {
				return true
			}
		}
	}
	var raw json.RawMessage
	if c.ctx.Err() == nil && c.client.Get(c.ctx, path, &raw) == nil && json.Unmarshal(raw, out) == nil {
		c.store(file, raw)
		return true
	}
	return cached != nil && json.Unmarshal(cached, out) == nil
}

// completionCacheDir is where answers are kept: the user's cache folder
// (CARGOFORGE_CACHE_DIR overrides it).
func completionCacheDir() string {
	if dir := os.Getenv("CARGOFORGE_CACHE_DIR"); dir != "" {
		return filepath.Join(dir, "completion")
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(base, "cargoforge", "completion")
}

// cacheFile is the file for one API path, per API and sign-in, so a
// different account never sees another's names. The token itself isn't
// stored, only a hash of it.
func (c *completer) cacheFile(path string) string {
	dir := completionCacheDir()
	if dir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(c.apiURL + "\x00" + c.token + "\x00" + path))
	return filepath.Join(dir, hex.EncodeToString(sum[:16])+".json")
}

func (c *completer) store(file string, data []byte) {
	if file == "" {
		return
	}
	dir := filepath.Dir(file)
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return
	}
	_, werr := tmp.Write(data)
	if tmp.Close() != nil || werr != nil || os.Rename(tmp.Name(), file) != nil {
		_ = os.Remove(tmp.Name())
		return
	}
	// Keep it small: answers too old to be a fallback go.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > completeStaleMax {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
