// Copyright (c) 2015-present Mattermost, Inc. All Rights Reserved.
// See License.txt for license information.

package main

import (
	"flag"
	"os"
	"os/signal"
	"syscall"

	"github.com/mattermost/mattermost/server/public/shared/mlog"
	"github.com/robfig/cron/v3"

	"github.com/mattermost/mattermost-mattermod/metrics"
	"github.com/mattermost/mattermost-mattermod/server"
)

var (
	configFile string
)

func init() {
	flag.StringVar(&configFile, "config", "config-mattermod.json", "")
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

	// Metrics system
	metricsProvider := metrics.NewPrometheusProvider()
	metricsServer := metrics.NewServer(config.MetricsServerPort, metricsProvider.Handler(), true)
	metricsServer.Start()
	defer metricsServer.Stop()

	mlog.Info("Loaded config", mlog.String("filename", configFile))
	s, err := server.New(config, metricsProvider)
	if err != nil {
		mlog.Error("unable to start server", mlog.Err(err))
		return err
	}

	mlog.Info("Starting Mattermod Server")
	s.Start()

	c := cron.New()

	_, err = c.AddFunc("10 2 * * *", s.RefreshMembers)
	if err != nil {
		mlog.Error("failed adding RefreshMembers cron", mlog.Err(err))
	}

	c.Start()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGINT, syscall.SIGTERM)

	<-sig
	mlog.Info("Stopping Mattermod Server")

	c.Stop()

	if err = s.Stop(); err != nil {
		mlog.Error("error while shutting down server", mlog.Err(err))
		return err
	}
	mlog.Info("Stopped Mattermod Server")
	return nil
}
