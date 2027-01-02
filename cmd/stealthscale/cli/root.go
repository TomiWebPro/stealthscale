package cli

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/tcnksm/go-latest"
	"github.com/tomiwebpro/stealthscale/hscontrol/types"
)

var cfgFile string = ""

func init() {
	if len(os.Args) > 1 &&
		(os.Args[1] == "version" || os.Args[1] == "mockoidc" || os.Args[1] == "completion" || os.Args[1] == "tray") {
		return
	}

	cobra.OnInitialize(initConfig)
	defaultCfg := "/etc/stealthscale/config.yaml"
	if runtime.GOOS == "windows" {
		if pd := os.Getenv("ProgramData"); pd != "" {
			defaultCfg = filepath.Join(pd, "stealthscale", "config.yaml")
		} else {
			defaultCfg = `C:\ProgramData\stealthscale\config.yaml`
		}
	} else if runtime.GOOS == "darwin" {
		defaultCfg = "/usr/local/etc/stealthscale/config.yaml"
	}
	rootCmd.PersistentFlags().
		StringVarP(&cfgFile, "config", "c", "", "config file (default is "+defaultCfg+")")
	rootCmd.PersistentFlags().
		StringP("output", "o", "", "Output format. Empty for human-readable, 'json', 'json-line' or 'yaml'")
	rootCmd.PersistentFlags().
		Bool("force", false, "Disable prompts and forces the execution")

	// Re-enable usage output only for flag-parsing errors; runtime errors
	// from [cobra.Command.RunE] should never dump usage text.
	rootCmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		cmd.SilenceUsage = false

		return err
	})
}

func initConfig() {
	if cfgFile == "" {
		cfgFile = os.Getenv("STEALTHSCALE_CONFIG")
	}

	if cfgFile != "" {
		err := types.LoadConfig(cfgFile, true)
		if err != nil {
			log.Fatal().Caller().Err(err).Msgf("error loading config file %s", cfgFile)
		}
	} else {
		err := types.LoadConfig("", false)
		if err != nil {
			log.Fatal().Caller().Err(err).Msgf("error loading config")
		}
	}

	machineOutput := hasMachineOutputFlag()

	// If the user has requested a "node" readable format,
	// then disable login so the output remains valid.
	if machineOutput {
		zerolog.SetGlobalLevel(zerolog.Disabled)
	}

	logFormat := viper.GetString("log.format")
	if logFormat == types.JSONLogFormat {
		log.Logger = log.Output(os.Stdout)
	}

	disableUpdateCheck := viper.GetBool("disable_check_updates")
	if !disableUpdateCheck && !machineOutput {
		versionInfo := types.GetVersionInfo()
		if (runtime.GOOS == "linux" || runtime.GOOS == "darwin" || runtime.GOOS == "windows") &&
			!versionInfo.Dirty {
			githubTag := &latest.GithubTag{
				Owner:         "tomiwebpro",
				Repository:    "stealthscale",
				TagFilterFunc: filterPreReleasesIfStable(func() string { return versionInfo.Version }),
			}

			res, err := latest.Check(githubTag, versionInfo.Version)
			if err == nil && res.Outdated {
				//nolint
				log.Warn().Msgf(
					"An updated version of StealthScale has been found (%s vs. your current %s). Check it out https://github.com/tomiwebpro/stealthscale/releases\n",
					res.Current,
					versionInfo.Version,
				)
			}
		}
	}
}

var prereleases = []string{"alpha", "beta", "rc", "dev"}

func isPreReleaseVersion(version string) bool {
	return slices.ContainsFunc(prereleases, func(unstable string) bool {
		return strings.Contains(version, unstable)
	})
}

// filterPreReleasesIfStable returns a function that filters out
// pre-release tags if the current version is stable.
// If the current version is a pre-release, it does not filter anything.
// versionFunc is a function that returns the current version string, it is
// a func for testability.
func filterPreReleasesIfStable(versionFunc func() string) func(string) bool {
	return func(tag string) bool {
		version := versionFunc()

		// If we are on a pre-release version, then we do not filter anything
		// as we want to recommend the user the latest pre-release.
		if isPreReleaseVersion(version) {
			return false
		}

		// If we are on a stable release, filter out pre-releases.
		return isPreReleaseVersion(tag)
	}
}

var rootCmd = &cobra.Command{
	Use:   "stealthscale",
	Short: "stealthscale - private, disguised peer-to-peer network",
	Long: `
stealthscale is a self-hosted private mesh network that replaces WireGuard
with the VLESS+XRay+uTLS transport so traffic blends in with ordinary TLS.

Run 'stscale' with no arguments in a terminal to open the friendly dashboard.

https://github.com/tomiwebpro/stealthscale`,
	SilenceErrors: true,
	SilenceUsage:  true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if isInteractiveTTY() && !hasMachineOutputFlag() {
			return runHomeTUI(cmd)
		}

		return cmd.Help()
	},
}

func Execute() {
	cmd, err := rootCmd.ExecuteC()
	if err != nil {
		outputFormat, _ := cmd.Flags().GetString("output")
		printError(err, outputFormat)
		os.Exit(1)
	}
}
