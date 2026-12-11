package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/splitio/split-synchronizer/v5/splitio"
	"github.com/splitio/split-synchronizer/v5/splitio/common"
	cconf "github.com/splitio/split-synchronizer/v5/splitio/common/conf"
	"github.com/splitio/split-synchronizer/v5/splitio/log"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy"
	"github.com/splitio/split-synchronizer/v5/splitio/proxy/conf"
)

const (
	exitCodeSuccess     = 0
	exitCodeConfigError = 1
)

func parseCliArgs() (*cconf.CliFlags, *int64) {
	cliArgs := cconf.ParseCliArgs(&conf.Main{})
	var explicitCacheSize *int64
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "http-cache-size" {
			value := f.Value.(flag.Getter).Get().(int64)
			explicitCacheSize = &value
		}
	})
	return cliArgs, explicitCacheSize
}

func setupConfig(cliArgs *cconf.CliFlags, explicitCacheSize *int64) (*conf.Main, error) {
	proxyConf := conf.Main{}
	cconf.PopulateDefaults(&proxyConf)

	if path := *cliArgs.ConfigFile; path != "" {
		err := cconf.PopulateConfigFromFile(path, &proxyConf)
		if err != nil {
			return nil, fmt.Errorf("error parsing config file: %w", err)
		}
	}

	cconf.PopulateFromArguments(&proxyConf, cliArgs.RawConfig)
	if explicitCacheSize != nil {
		proxyConf.Server.SetHTTPCacheSize(*explicitCacheSize)
	}

	var err error
	proxyConf.FlagSetsFilter, err = cconf.ValidateFlagsets(proxyConf.FlagSetsFilter)
	return &proxyConf, err
}

func main() {
	fmt.Println(splitio.ASCILogo)
	fmt.Printf("\nSplit Proxy - Version: %s (%s) \n", splitio.Version, splitio.CommitVersion)

	cliArgs, explicitCacheSize := parseCliArgs()
	if *cliArgs.VersionInfo { //already printed, we can now exit
		os.Exit(exitCodeSuccess)
	}

	if fn := *cliArgs.WriteDefaultConfigFile; fn != "" {
		if err := cconf.WriteDefaultConfigFile(fn, &conf.Main{}); err != nil {
			fmt.Printf("error writing config file with default values: %s", err.Error())
			os.Exit(exitCodeConfigError)
		}
		fmt.Println("Configuration file written successfully to: ", fn)
		os.Exit(exitCodeSuccess)
	}

	cfg, err := setupConfig(cliArgs, explicitCacheSize)
	if err != nil {
		var fsErr cconf.FlagSetValidationError
		if errors.As(err, &fsErr) {
			fmt.Println("error processing flagsets: ", err.Error())
		} else {
			fmt.Println("error processing config: ", err)
			os.Exit(exitCodeConfigError)
		}
	}

	logger := log.BuildFromConfig(&cfg.Logging, "Split-Proxy", &cfg.Integrations.Slack)
	err = proxy.Start(logger, cfg)

	if err == nil {
		return
	}

	var initError *common.InitializationError
	if errors.As(err, &initError) {
		logger.Error("Failed to initialize the split sync: ", initError)
		os.Exit(initError.ExitCode())
	}

	os.Exit(common.ExitUndefined)
}
