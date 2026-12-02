// Copyright (c) 2015-present Mattermost, Inc. All Rights Reserved.
// See License.txt for license information.

package main

import (
	"errors"
	"flag"
	"os"

	"github.com/mattermost/mattermost/server/public/shared/mlog"

	"github.com/mattermost/mattermost-mattermod/server"
)

var (
	configFile     string
	migrateVersion int
)

func init() {
	flag.StringVar(&configFile, "config", "config-mattermod.json", "")
	flag.IntVar(&migrateVersion, "migration_version", -1, "Specify the target version to migrate to.")
}

func main() {
	flag.Parse()

	if err := run(); err != nil {
		os.Exit(1)
	}
}

func run() error {
	config, err := server.GetConfig(configFile)
	if err != nil {
		mlog.Error("unable to load server config", mlog.Err(err), mlog.String("file", configFile))
		return err
	}
	logger, err := server.SetupLogging(config)
	if err != nil {
		mlog.Error("unable to configure logging", mlog.Err(err))
		return err
	}
	defer func() { _ = logger.Shutdown() }()

	if migrateVersion == -1 {
		mlog.Error("Please set \"-migration_version\" flag to the target version")
		return errors.New("migration_version flag not set")
	}

	err = runMigrations(config.DriverName, config.DataSource, migrateVersion)
	if err != nil {
		mlog.Error("Failed to run migrations", mlog.Err(err))
		return err
	}
	return nil
}
