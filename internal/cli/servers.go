package cli

import (
	"context"
	"fmt"
	"strings"
)

// servers --------------------------------------------------------------------
//
// A Fleet team's dedicated servers, read-only (docs/dedicated-servers.md),
// from the same endpoint as the dashboard's Servers page. Nothing here
// changes a server. Behind the dedicated_servers_view feature flag.

const serversFlag = "dedicated_servers_view"

type serverProject struct {
	ID                    string  `json:"id"`
	Name                  string  `json:"name"`
	DeploymentActualState *string `json:"deployment_actual_state"`
}

type serverNow struct {
	CPUPercent        *float64 `json:"cpu_percent"`
	MemoryPercent     *float64 `json:"memory_percent"`
	DiskPercent       *float64 `json:"disk_percent"`
	LoadPerCore       *float64 `json:"load_per_core"`
	RunningContainers *int     `json:"running_containers"`
}

type server struct {
	ID                   string          `json:"id"`
	Name                 string          `json:"name"`
	Label                string          `json:"label"`
	Region               string          `json:"region"`
	RegionLabel          string          `json:"region_label"`
	Location             *string         `json:"location"`
	Status               string          `json:"status"`
	CPUCount             *int            `json:"cpu_count"`
	TotalMemoryMB        *int            `json:"total_memory_mb"`
	StorageSizeMB        *int            `json:"storage_size_mb"`
	StorageFreeMB        *int            `json:"storage_free_mb"`
	Now                  *serverNow      `json:"now"`
	Uptime24hPercent     *float64        `json:"uptime_24h_percent"`
	Uptime30dPercent     *float64        `json:"uptime_30d_percent"`
	MemoryReservedMB     int             `json:"memory_reserved_mb"`
	MemoryUsableMB       *int            `json:"memory_usable_mb"`
	DiskHealth           *string         `json:"disk_health"`
	FailoverBubble       bool            `json:"failover_bubble"`
	FailoverMates        int             `json:"failover_mates"`
	HealthyFailoverMates int             `json:"healthy_failover_mates"`
	Projects             []serverProject `json:"projects"`
	TeammatesProjects    int             `json:"teammates_projects"`
}

type serversResponse struct {
	Servers           []server `json:"servers"`
	ProjectsElsewhere []struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Region string `json:"region"`
	} `json:"projects_elsewhere"`
}

func gbText(mb *int) string {
	if mb == nil {
		return "?"
	}
	return fmt.Sprintf("%.0f GB", float64(*mb)/1024)
}

func pctText(v *float64) string {
	if v == nil {
		return "?"
	}
	return fmt.Sprintf("%.0f%%", *v)
}

func (s server) failoverText() string {
	if !s.FailoverBubble {
		return "fails over to shared servers"
	}
	if s.FailoverMates == 0 {
		return "no failover (your only server in this region)"
	}
	return fmt.Sprintf("fails over to your other %d in this region (%d up)", s.FailoverMates, s.HealthyFailoverMates)
}

func (a *App) servers(ctx context.Context, args []string) error {
	fs := a.flags("servers [--json]", "servers")
	asJSON := fs.Bool("json", false, "print them as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, serversFlag, "`cargoforge servers`"); err != nil {
		return err
	}
	var resp serversResponse
	if err := client.Get(ctx, "/servers", &resp); err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(resp)
	}
	if len(resp.Servers) == 0 {
		a.printf("Your team has no dedicated server. The Fleet plan gives you one or more: ask support.\n")
		return nil
	}
	for i, s := range resp.Servers {
		if i > 0 {
			a.printf("\n")
		}
		a.printf("%s  %s\n", s.Label, strings.ReplaceAll(s.Status, "_", " "))
		cores := "?"
		if s.CPUCount != nil {
			cores = fmt.Sprint(*s.CPUCount)
		}
		a.printf("  %s cores, %s RAM, %s storage free of %s\n", cores, gbText(s.TotalMemoryMB), gbText(s.StorageFreeMB), gbText(s.StorageSizeMB))
		if s.Now != nil {
			a.printf("  now: CPU %s, memory %s, disk %s\n", pctText(s.Now.CPUPercent), pctText(s.Now.MemoryPercent), pctText(s.Now.DiskPercent))
		}
		if s.Uptime30dPercent != nil {
			a.printf("  uptime: %.2f%% over 30 days\n", *s.Uptime30dPercent)
		}
		reserved := s.MemoryReservedMB
		a.printf("  memory reserved by projects: %s of %s\n", gbText(&reserved), gbText(s.MemoryUsableMB))
		a.printf("  %s\n", s.failoverText())
		names := make([]string, 0, len(s.Projects))
		for _, p := range s.Projects {
			names = append(names, p.Name)
		}
		if s.TeammatesProjects > 0 {
			names = append(names, fmt.Sprintf("%d of your teammates'", s.TeammatesProjects))
		}
		if len(names) == 0 {
			a.printf("  projects: none\n")
		} else {
			a.printf("  projects: %s\n", strings.Join(names, ", "))
		}
	}
	if len(resp.ProjectsElsewhere) > 0 {
		names := make([]string, 0, len(resp.ProjectsElsewhere))
		for _, p := range resp.ProjectsElsewhere {
			names = append(names, p.Name)
		}
		a.printf("\nOn shared servers in a region where you have one: %s. Ask support to move them.\n", strings.Join(names, ", "))
	}
	return nil
}
