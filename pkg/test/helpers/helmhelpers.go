package helpers

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/rest"
)

const (
	kubevirtControlPlaneEndpointHost = "10.0.0.1"
	kubevirtControlPlaneEndpointPort = 6443
)

// installKommodityClusterChart loads the kommodity-cluster Helm chart, applies the infrastructure
// overrides, and installs the chart. Returns the loaded values for caller inspection.
func installKommodityClusterChart(
	t *testing.T,
	env TestEnvironment,
	releaseName string,
	namespace string,
	infra Infrastructure,
) chartutil.Values {
	t.Helper()

	return installKommodityClusterChartCfg(t, env.KommodityCfg, releaseName, namespace, infra)
}

// installKommodityClusterChartCfg is the config-based variant of
// installKommodityClusterChart for environments that don't use the shared
// TestEnvironment (e.g. the Docker provider's own rig).
func installKommodityClusterChartCfg(
	t *testing.T,
	kommodityCfg *rest.Config,
	releaseName string,
	namespace string,
	infra Infrastructure,
) chartutil.Values {
	t.Helper()

	repoRoot, err := FindRepoRoot()
	require.NoError(t, err)

	chartPath := filepath.Join(repoRoot, "charts", "kommodity-cluster")
	valuesPath := filepath.Join(repoRoot, "charts", "kommodity-cluster", infra.ValuesFile())

	cfg := new(action.Configuration)
	restGetter := genericclioptions.NewConfigFlags(false)
	apiServer := kommodityCfg.Host
	// Pin the kubeconfig to an empty file so helm talks only to the test
	// container and never resolves contexts from the developer's ~/.kube/config.
	emptyKubeconfig := os.DevNull
	restGetter.KubeConfig = &emptyKubeconfig
	restGetter.APIServer = &apiServer
	restGetter.Namespace = &namespace

	err = cfg.Init(restGetter, namespace, "secret", func(string, ...any) {})
	require.NoError(t, err)

	chart, err := loader.Load(chartPath)
	require.NoError(t, err)

	values, err := chartutil.ReadValuesFile(valuesPath)
	require.NoError(t, err)

	for key, value := range infra.Overrides() {
		err := setNestedValue(values, key, value)
		require.NoError(t, err)
	}

	installer := action.NewInstall(cfg)
	installer.ReleaseName = releaseName
	installer.Namespace = namespace
	installer.Wait = false

	_, err = installer.Run(chart, values)
	require.NoError(t, err)

	return values
}

// InstallKommodityClusterChartDocker installs the kommodity helm chart with
// the default (Docker provider) values.
func InstallKommodityClusterChartDocker(
	t *testing.T,
	kommodityCfg *rest.Config,
	releaseName string,
	namespace string,
) {
	t.Helper()

	installKommodityClusterChartCfg(t, kommodityCfg, releaseName, namespace, DockerInfra{})
}

// InstallKommodityClusterChartScaleway installs the kommodity-cluster helm chart with Scaleway values.
func InstallKommodityClusterChartScaleway(
	t *testing.T,
	env TestEnvironment,
	releaseName string,
	namespace string,
	scalewayProjectID string,
) string {
	t.Helper()

	values := installKommodityClusterChart(t, env, releaseName, namespace, ScalewayInfra{
		ProjectID: scalewayProjectID,
	})

	scalewayDefaultZone, err := getNestedString(values, "kommodity.nodepools.default.zone")
	require.NoError(t, err)

	return scalewayDefaultZone
}

// InstallKommodityClusterChartHetzner installs the kommodity-cluster helm chart with Hetzner values.
func InstallKommodityClusterChartHetzner(
	t *testing.T,
	env TestEnvironment,
	releaseName string,
	namespace string,
) {
	t.Helper()

	installKommodityClusterChart(t, env, releaseName, namespace, HetznerInfra{})
}

// InstallKommodityClusterChartKubevirt installs the kommodity-cluster helm chart with KubeVirt values.
func InstallKommodityClusterChartKubevirt(
	t *testing.T,
	env TestEnvironment,
	releaseName string,
	namespace string,
	infraClusterNamespace string,
) {
	t.Helper()

	installKommodityClusterChart(t, env, releaseName, namespace, KubevirtInfra{
		InfraClusterNamespace:    infraClusterNamespace,
		ControlPlaneEndpointHost: kubevirtControlPlaneEndpointHost,
		ControlPlaneEndpointPort: kubevirtControlPlaneEndpointPort,
	})
}

// InstallKommodityClusterChartByot installs the kommodity-cluster helm chart with BYOT values.
func InstallKommodityClusterChartByot(
	t *testing.T,
	env TestEnvironment,
	releaseName string,
	namespace string,
	infra ByotInfra,
) {
	t.Helper()

	installKommodityClusterChart(t, env, releaseName, namespace, infra)
}

// UpgradeKommodityClusterChartByot upgrades an existing BYOT release with new
// infra overrides, re-creating any manually deleted machine resources.
func UpgradeKommodityClusterChartByot(
	t *testing.T,
	env TestEnvironment,
	releaseName string,
	namespace string,
	infra ByotInfra,
) {
	t.Helper()

	repoRoot, err := FindRepoRoot()
	require.NoError(t, err)

	chartPath := filepath.Join(repoRoot, "charts", "kommodity-cluster")
	valuesPath := filepath.Join(repoRoot, "charts", "kommodity-cluster", infra.ValuesFile())

	cfg := new(action.Configuration)
	restGetter := genericclioptions.NewConfigFlags(false)
	apiServer := env.KommodityCfg.Host
	restGetter.APIServer = &apiServer
	restGetter.Namespace = &namespace

	err = cfg.Init(restGetter, namespace, "secret", func(string, ...any) {})
	require.NoError(t, err)

	chart, err := loader.Load(chartPath)
	require.NoError(t, err)

	values, err := chartutil.ReadValuesFile(valuesPath)
	require.NoError(t, err)

	for key, value := range infra.Overrides() {
		err := setNestedValue(values, key, value)
		require.NoError(t, err)
	}

	upgrader := action.NewUpgrade(cfg)
	upgrader.Namespace = namespace
	upgrader.Wait = false

	_, err = upgrader.Run(releaseName, chart, values)
	require.NoError(t, err)
}

// UninstallKommodityClusterChart uninstalls the kommodity-cluster helm chart with the specified parameters.
func UninstallKommodityClusterChart(t *testing.T, env TestEnvironment, releaseName string, namespace string) {
	t.Helper()

	cfg := new(action.Configuration)
	restGetter := genericclioptions.NewConfigFlags(false)
	apiServer := env.KommodityCfg.Host
	// Pin the kubeconfig to an empty file so helm talks only to the test
	// container and never resolves contexts from the developer's ~/.kube/config.
	emptyKubeconfig := os.DevNull
	restGetter.KubeConfig = &emptyKubeconfig
	restGetter.APIServer = &apiServer
	restGetter.Namespace = &namespace

	err := cfg.Init(restGetter, namespace, "secret", func(string, ...any) {})
	require.NoError(t, err)

	uninstaller := action.NewUninstall(cfg)

	_, err = uninstaller.Run(releaseName)
	require.NoError(t, err)
}
