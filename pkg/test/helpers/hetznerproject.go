package helpers

import (
	"context"
	"fmt"
	"io"
	"log"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	k8s_wait "k8s.io/apimachinery/pkg/util/wait"
)

const (
	// HetznerRunLabel marks what one run of the upgrade test created itself: snapshots and the servers of the
	// manual check. Resources CAPH creates carry the label of their cluster instead.
	HetznerRunLabel = "kommodity-e2e-run"

	hetznerClusterLabelPrefix = "caph-cluster-"

	// hetznerSweepInterval leaves time for servers to go away, which a network waits for.
	hetznerSweepInterval = 5 * time.Second
	hetznerSweepTimeout  = 5 * time.Minute

	hetznerLoadBalancerType    = "lb11"
	hetznerPrimaryIPv4         = "ipv4"
	hetznerSnapshotGB          = 1.0
	hetznerHoursPerMonth       = 730.0
	hetznerMinutesPerHour      = 60.0
	hetznerUploadMinutes       = 2
	hetznerUpgradeSnapshots    = 2  // the Talos version before and after the upgrade
	hetznerClusterSetupMinutes = 10 // creating and deleting it
	// hetznerSoakClusterMinutes is how long the soak finds upgrades for one cluster.
	hetznerSoakClusterMinutes = 60
)

// HetznerRun identifies the resources of one test run. Its clusters are named <ID>-<suffix>.
type HetznerRun struct {
	ID string
}

// NewHetznerRun returns the run with this ID.
func NewHetznerRun(runID string) HetznerRun {
	return HetznerRun{ID: runID}
}

// clustersOf returns the clusters of the run that labels name.
func (r HetznerRun) clustersOf(labels map[string]string) []string {
	var clusters []string

	for label := range labels {
		cluster, found := strings.CutPrefix(label, hetznerClusterLabelPrefix)
		if found && strings.HasPrefix(cluster, r.ID+"-") {
			clusters = append(clusters, cluster)
		}
	}

	return clusters
}

// owns reports whether a resource with these labels belongs to the run.
func (r HetznerRun) owns(labels map[string]string) bool {
	return labels[HetznerRunLabel] == r.ID || len(r.clustersOf(labels)) > 0
}

// hetznerResource is one resource in the project.
type hetznerResource struct {
	kind   string
	id     int64
	name   string
	labels map[string]string
	remove func(ctx context.Context) error
}

func (r hetznerResource) String() string {
	return fmt.Sprintf("%s %s (%d)", r.kind, r.name, r.id)
}

// CheckHetznerProject fails when the project holds anything that does not belong to the run. The test deletes by
// label and ends with a check that the project is empty, so it needs a project of its own.
func CheckHetznerProject(ctx context.Context, run HetznerRun) error {
	client, err := getHetznerClient()
	if err != nil {
		return err
	}

	return checkHetznerProject(ctx, client, run.owns)
}

// VerifyHetznerProjectEmpty fails when anything is left in the project, whoever created it.
func VerifyHetznerProjectEmpty(ctx context.Context) error {
	client, err := getHetznerClient()
	if err != nil {
		return err
	}

	return checkHetznerProject(ctx, client, func(map[string]string) bool { return false })
}

func checkHetznerProject(ctx context.Context, client *hcloud.Client, allowed func(map[string]string) bool) error {
	resources, err := listHetznerProject(ctx, client)
	if err != nil {
		return err
	}

	var found []string

	for _, resource := range resources {
		if !allowed(resource.labels) {
			found = append(found, resource.String())
		}
	}

	if len(found) > 0 {
		return fmt.Errorf("%w: %s", errHetznerProjectNotEmpty, strings.Join(found, ", "))
	}

	return nil
}

// SweepHetznerRun deletes everything the run left in the project and keeps trying until it is gone: servers go
// asynchronously, and networks and placement groups cannot be deleted before them. kommodity must be stopped first,
// because CAPH creates the servers of a cluster that still exists again.
func SweepHetznerRun(ctx context.Context, run HetznerRun) error {
	client, err := getHetznerClient()
	if err != nil {
		return err
	}

	return sweepHetznerRun(ctx, client, run, hetznerSweepInterval, hetznerSweepTimeout)
}

func sweepHetznerRun(
	ctx context.Context,
	client *hcloud.Client,
	run HetznerRun,
	interval time.Duration,
	timeout time.Duration,
) error {
	var left []hetznerResource

	err := k8s_wait.PollUntilContextTimeout(ctx, interval, timeout, true,
		func(pollCtx context.Context) (bool, error) {
			resources, listErr := listHetznerProject(pollCtx, client)
			if listErr != nil {
				// Giving up here would leave servers running, so an API error is retried.
				log.Printf("Hetzner cleanup: %v", listErr)

				return false, nil
			}

			left = slices.DeleteFunc(resources, func(resource hetznerResource) bool {
				return !run.owns(resource.labels)
			})
			if len(left) == 0 {
				return true, nil
			}

			var clusters []string
			for _, resource := range left {
				clusters = append(clusters, run.clustersOf(resource.labels)...)
			}

			slices.Sort(clusters)

			for _, cluster := range slices.Compact(clusters) {
				cleanupHetznerClusterResources(pollCtx, client, cluster)
			}

			for _, resource := range left {
				if resource.labels[HetznerRunLabel] == run.ID {
					logHetznerCleanup(resource.kind, resource.name, resource.remove(pollCtx))
				}
			}

			return false, nil
		})
	if err != nil {
		return fmt.Errorf("resources of run %s are left, delete them by hand: %v: %w", run.ID, left, err)
	}

	return nil
}

// listHetznerProject lists everything in the project that costs money or belongs to a cluster. SSH keys and
// firewalls are free and may be part of a project's setup, so they are not listed.
func listHetznerProject(ctx context.Context, client *hcloud.Client) ([]hetznerResource, error) {
	var resources []hetznerResource

	listers := []func(context.Context, *hcloud.Client) ([]hetznerResource, error){
		listHetznerServers, listHetznerLoadBalancers, listHetznerNetworks, listHetznerPlacementGroups,
		listHetznerVolumes, listHetznerSnapshots, listHetznerPrimaryIPs, listHetznerFloatingIPs,
	}

	for _, lister := range listers {
		found, err := lister(ctx, client)
		if err != nil {
			return nil, fmt.Errorf("failed to list the Hetzner project: %w", err)
		}

		resources = append(resources, found...)
	}

	return resources, nil
}

// convertHetzner turns the result of one list call into resources.
func convertHetzner[T any](items []T, err error, convert func(item T) hetznerResource) ([]hetznerResource, error) {
	if err != nil {
		return nil, err
	}

	resources := make([]hetznerResource, 0, len(items))
	for _, item := range items {
		resources = append(resources, convert(item))
	}

	return resources, nil
}

func listHetznerServers(ctx context.Context, client *hcloud.Client) ([]hetznerResource, error) {
	servers, err := client.Server.All(ctx)

	return convertHetzner(servers, err, func(server *hcloud.Server) hetznerResource {
		return hetznerResource{"server", server.ID, server.Name, server.Labels, func(ctx context.Context) error {
			_, _, err := client.Server.DeleteWithResult(ctx, server)

			return err //nolint:wrapcheck // logged with the kind and name of the resource
		}}
	})
}

func listHetznerLoadBalancers(ctx context.Context, client *hcloud.Client) ([]hetznerResource, error) {
	balancers, err := client.LoadBalancer.All(ctx)

	return convertHetzner(balancers, err, func(balancer *hcloud.LoadBalancer) hetznerResource {
		return hetznerResource{"load balancer", balancer.ID, balancer.Name, balancer.Labels,
			func(ctx context.Context) error {
				_, err := client.LoadBalancer.Delete(ctx, balancer)

				return err //nolint:wrapcheck // logged with the kind and name of the resource
			}}
	})
}

func listHetznerNetworks(ctx context.Context, client *hcloud.Client) ([]hetznerResource, error) {
	networks, err := client.Network.All(ctx)

	return convertHetzner(networks, err, func(network *hcloud.Network) hetznerResource {
		return hetznerResource{"network", network.ID, network.Name, network.Labels, func(ctx context.Context) error {
			_, err := client.Network.Delete(ctx, network)

			return err //nolint:wrapcheck // logged with the kind and name of the resource
		}}
	})
}

func listHetznerPlacementGroups(ctx context.Context, client *hcloud.Client) ([]hetznerResource, error) {
	groups, err := client.PlacementGroup.All(ctx)

	return convertHetzner(groups, err, func(group *hcloud.PlacementGroup) hetznerResource {
		return hetznerResource{"placement group", group.ID, group.Name, group.Labels,
			func(ctx context.Context) error {
				_, err := client.PlacementGroup.Delete(ctx, group)

				return err //nolint:wrapcheck // logged with the kind and name of the resource
			}}
	})
}

func listHetznerVolumes(ctx context.Context, client *hcloud.Client) ([]hetznerResource, error) {
	volumes, err := client.Volume.All(ctx)

	return convertHetzner(volumes, err, func(volume *hcloud.Volume) hetznerResource {
		return hetznerResource{"volume", volume.ID, volume.Name, volume.Labels, func(ctx context.Context) error {
			_, err := client.Volume.Delete(ctx, volume)

			return err //nolint:wrapcheck // logged with the kind and name of the resource
		}}
	})
}

func listHetznerSnapshots(ctx context.Context, client *hcloud.Client) ([]hetznerResource, error) {
	images, err := client.Image.AllWithOpts(ctx, hcloud.ImageListOpts{
		Type: []hcloud.ImageType{hcloud.ImageTypeSnapshot},
	})

	return convertHetzner(images, err, func(image *hcloud.Image) hetznerResource {
		return hetznerResource{"snapshot", image.ID, image.Description, image.Labels,
			func(ctx context.Context) error {
				_, err := client.Image.Delete(ctx, image)

				return err //nolint:wrapcheck // logged with the kind and name of the resource
			}}
	})
}

func listHetznerPrimaryIPs(ctx context.Context, client *hcloud.Client) ([]hetznerResource, error) {
	ips, err := client.PrimaryIP.All(ctx)

	return convertHetzner(ips, err, func(primary *hcloud.PrimaryIP) hetznerResource {
		return hetznerResource{"primary IP", primary.ID, primary.Name, primary.Labels,
			func(ctx context.Context) error {
				_, err := client.PrimaryIP.Delete(ctx, primary)

				return err //nolint:wrapcheck // logged with the kind and name of the resource
			}}
	})
}

func listHetznerFloatingIPs(ctx context.Context, client *hcloud.Client) ([]hetznerResource, error) {
	ips, err := client.FloatingIP.All(ctx)

	return convertHetzner(ips, err, func(floating *hcloud.FloatingIP) hetznerResource {
		return hetznerResource{"floating IP", floating.ID, floating.Name, floating.Labels,
			func(ctx context.Context) error {
				_, err := client.FloatingIP.Delete(ctx, floating)

				return err //nolint:wrapcheck // logged with the kind and name of the resource
			}}
	})
}

// HetznerPhase is a part of a run in which a fixed set of servers exists.
type HetznerPhase struct {
	Name          string
	Servers       int
	LoadBalancers int
	Minutes       int
}

// HetznerPlan is what a run orders.
type HetznerPlan struct {
	ServerType string
	Location   string
	Snapshots  int
	Phases     []HetznerPhase
}

// hetznerStepMinutes are what the rows took with 3 control plane nodes and 2 workers, rounded up.
func hetznerStepMinutes(step string) int {
	minutes := map[string]int{
		"1": 0, "2": 4, "3": 11, "4": 5, "5": 12, "6": 2, "7": 9, "8": 28, "18": 10, "19": 12, //nolint:mnd // see above
	}

	return minutes[step]
}

// NewHetznerUpgradePlan returns the plan for these rows of the upgrade matrix.
func NewHetznerUpgradePlan(steps []string, config HetznerPlanConfig) HetznerPlan {
	plan := HetznerPlan{
		ServerType: config.ServerType,
		Location:   config.Location,
		Snapshots:  hetznerUpgradeSnapshots,
	}

	for _, group := range HetznerStepGroups() {
		phase := HetznerPhase{
			Name:          "cluster " + group.Cluster,
			Servers:       config.ControlPlanes + config.Workers,
			LoadBalancers: 1,
			Minutes:       hetznerClusterSetupMinutes,
		}

		var selected []string

		for _, step := range group.Steps {
			if !slices.Contains(steps, step) {
				continue
			}

			selected = append(selected, step)
			phase.Minutes += hetznerStepMinutes(step)

			if step == "6" {
				phase.Servers++
			}
		}

		if len(selected) == 0 {
			continue
		}

		phase.Name += " (rows " + strings.Join(selected, ", ") + ")"
		plan.Phases = append(plan.Phases, phase)
	}

	return plan
}

// NewHetznerManualPlan returns the plan of the manual check: a control plane node, a worker and a throwaway node.
func NewHetznerManualPlan(config HetznerPlanConfig) HetznerPlan {
	return HetznerPlan{
		ServerType: config.ServerType,
		Location:   config.Location,
		Snapshots:  1,
		Phases:     []HetznerPhase{{Name: "manual check", Servers: 3, Minutes: 40}}, //nolint:mnd // see above
	}
}

// NewHetznerSoakPlan returns the plan of a soak: one cluster after another. An upgrade that has started is finished, so
// the last one can take longer.
func NewHetznerSoakPlan(minutes int, config HetznerPlanConfig) HetznerPlan {
	plan := HetznerPlan{ServerType: config.ServerType, Location: config.Location, Snapshots: 1}

	for number := 1; minutes > 0; number++ {
		plan.Phases = append(plan.Phases, HetznerPhase{
			Name:          fmt.Sprintf("soak cluster %d", number),
			Servers:       config.ControlPlanes + config.Workers,
			LoadBalancers: 1,
			Minutes:       hetznerClusterSetupMinutes + min(minutes, hetznerSoakClusterMinutes),
		})

		minutes -= hetznerSoakClusterMinutes
	}

	return plan
}

// NewHetznerSmokePlan returns the plan of the smoke test: rows 2 and 5 on one cluster.
func NewHetznerSmokePlan(config HetznerPlanConfig) HetznerPlan {
	return HetznerPlan{
		ServerType: config.ServerType,
		Location:   config.Location,
		Snapshots:  hetznerUpgradeSnapshots,
		Phases: []HetznerPhase{{
			Name: "smoke test", Servers: config.ControlPlanes + config.Workers, LoadBalancers: 1,
			// The two rows restart fewer nodes than with the full profile.
			Minutes: 15, //nolint:mnd // see above
		}},
	}
}

// HetznerPlanConfig is the size of the clusters.
type HetznerPlanConfig struct {
	ServerType    string
	Location      string
	ControlPlanes int
	Workers       int
}

// HetznerStepGroup is a set of matrix rows that share a cluster, in the order they run.
type HetznerStepGroup struct {
	Cluster string
	Steps   []string
}

// HetznerStepGroups returns the rows of the matrix by cluster. Row 7 runs before row 3, because a node that is
// already on the target version needs no installer, so nothing about the installer would be refused.
func HetznerStepGroups() []HetznerStepGroup {
	return []HetznerStepGroup{
		{Cluster: "a", Steps: []string{"1", "2", "7", "3", "6", "4"}},
		{Cluster: "b", Steps: []string{"5", "19"}},
		{Cluster: "c", Steps: []string{"18", "8"}},
	}
}

type hetznerHourlyPrices struct {
	server       float64
	primaryIP    float64
	loadBalancer float64
	snapshot     float64
	currency     string
}

// PrintHetznerEstimate writes what the plan costs at today's prices. Hetzner bills each started hour.
func PrintHetznerEstimate(ctx context.Context, output io.Writer, plan HetznerPlan) error {
	client, err := getHetznerClient()
	if err != nil {
		return err
	}

	return printHetznerEstimate(ctx, client, output, plan)
}

func printHetznerEstimate(ctx context.Context, client *hcloud.Client, output io.Writer, plan HetznerPlan) error {
	prices, err := hetznerPrices(ctx, client, plan)
	if err != nil {
		return err
	}

	minutes := plan.Snapshots * hetznerUploadMinutes
	total := float64(plan.Snapshots) * (prices.server + prices.primaryIP)
	maxServers := 1

	var report strings.Builder

	fmt.Fprintf(&report, "Estimate at current Hetzner prices (net, %s, location %s)\n", prices.currency, plan.Location)
	fmt.Fprintf(&report, "  %-32s %d x %s for %d min  %.3f\n",
		"snapshot uploads", plan.Snapshots, plan.ServerType, minutes, total)

	for _, phase := range plan.Phases {
		hours := math.Ceil(float64(phase.Minutes) / hetznerMinutesPerHour)
		cost := hours * (float64(phase.Servers)*(prices.server+prices.primaryIP) +
			float64(phase.LoadBalancers)*prices.loadBalancer)

		fmt.Fprintf(&report, "  %-32s %d x %s, %d load balancer, about %d min  %.3f\n",
			phase.Name, phase.Servers, plan.ServerType, phase.LoadBalancers, phase.Minutes, cost)

		total += cost
		minutes += phase.Minutes
		maxServers = max(maxServers, phase.Servers)
	}

	snapshots := float64(plan.Snapshots) * hetznerSnapshotGB * prices.snapshot *
		math.Ceil(float64(minutes)/hetznerMinutesPerHour)
	total += snapshots

	fmt.Fprintf(&report, "  %-32s %d  %.3f\n", "snapshot storage", plan.Snapshots, snapshots)
	fmt.Fprintf(&report, "Total about %.2f %s in about %d min. The minutes are guesses.\n",
		total, prices.currency, minutes)
	fmt.Fprintf(&report, "The project needs a limit of at least %d servers.\n", maxServers)

	_, err = io.WriteString(output, report.String())
	if err != nil {
		return fmt.Errorf("failed to write the estimate: %w", err)
	}

	return nil
}

func hetznerPrices(ctx context.Context, client *hcloud.Client, plan HetznerPlan) (hetznerHourlyPrices, error) {
	pricing, _, err := client.Pricing.Get(ctx)
	if err != nil {
		return hetznerHourlyPrices{}, fmt.Errorf("failed to get Hetzner prices: %w", err)
	}

	prices := hetznerHourlyPrices{currency: pricing.Currency}

	prices.server, err = hetznerServerPrice(ctx, client, plan.ServerType, plan.Location)
	if err != nil {
		return prices, err
	}

	prices.loadBalancer, err = parseHetznerPrice(hetznerLoadBalancerType, loadBalancerPrice(pricing, plan.Location))
	if err != nil {
		return prices, err
	}

	prices.primaryIP, err = parseHetznerPrice("primary IPv4", primaryIPPrice(pricing, plan.Location))
	if err != nil {
		return prices, err
	}

	prices.snapshot, err = parseHetznerPrice("snapshots", pricing.Image.PerGBMonth.Net)
	prices.snapshot /= hetznerHoursPerMonth

	return prices, err
}

func loadBalancerPrice(pricing hcloud.Pricing, location string) string {
	for _, balancerType := range pricing.LoadBalancerTypes {
		if balancerType.LoadBalancerType.Name != hetznerLoadBalancerType {
			continue
		}

		for _, price := range balancerType.Pricings {
			if price.Location.Name == location {
				return price.Hourly.Net
			}
		}
	}

	return ""
}

func primaryIPPrice(pricing hcloud.Pricing, location string) string {
	for _, addressType := range pricing.PrimaryIPs {
		if addressType.Type != hetznerPrimaryIPv4 {
			continue
		}

		for _, price := range addressType.Pricings {
			if price.Location == location {
				return price.Hourly.Net
			}
		}
	}

	return ""
}

// hetznerServerPrice returns the hourly price and fails when the type cannot be ordered in the location, so that a
// run does not find out after the snapshots are uploaded.
func hetznerServerPrice(
	ctx context.Context,
	client *hcloud.Client,
	name string,
	location string,
) (float64, error) {
	serverType, _, err := client.ServerType.GetByName(ctx, name)
	if err != nil {
		return 0, fmt.Errorf("failed to get server type %s: %w", name, err)
	}

	if serverType == nil {
		return 0, fmt.Errorf("%w: %s does not exist", errHetznerServerType, name)
	}

	for _, offer := range serverType.Locations {
		if offer.Location.Name == location && !offer.Available {
			return 0, fmt.Errorf("%w: %s is sold out in %s, set LOCATION or SERVER_TYPE",
				errHetznerServerType, name, location)
		}
	}

	for _, price := range serverType.Pricings {
		if price.Location.Name == location {
			return parseHetznerPrice(name, price.Hourly.Net)
		}
	}

	return 0, fmt.Errorf("%w: %s is not offered in %s", errHetznerServerType, name, location)
}

func parseHetznerPrice(name string, value string) (float64, error) {
	price, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, fmt.Errorf("%w for %s: %w", errHetznerPrice, name, err)
	}

	return price, nil
}
