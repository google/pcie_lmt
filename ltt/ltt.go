// Copyright 2023 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package main implements a standalone PCIe link training test tool.
package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"flag"
	
	
	log "github.com/golang/glog"
	lt "local/linktrain"
	pb "ltt_go.proto"
)

var (
	// git_hash := $(git rev-parse --short HEAD || echo 'development')
	// current_time = $(date +"%Y-%m-%d:T%H:%M:%S")
	// go -ldflags "-X main.version=$git_hash -X main.buildTime=$current_time" lmt.go
	// The init value here is stamped by the coder. The binary builder is expected to overwrite them.
	version   = "2024-05-17"
	buildTime = "unknown"

	getVer         = flag.Bool("version", false, "Return the version number.")
	cfgfn          = flag.String("cfgpb", "", "Config pbtxt file name")
	resfn          = flag.String("outpb", "result.pbtxt", "Result pbtxt file name")
	bus            = flag.String("bus", "", "Deprecated. Use -bdf instead. A comma-separted list of bus numbers.")
	bdf            = flag.String("bdf", "", "A comma-separted list of DDDD:BB:dd.f numbers.")
	method         = flag.String("method", "", "Link training method: retrain, retrain_with_eq, sbr, reenable, or speed_step")
	iterations     = flag.Int("iterations", 0, "The number of link training iterations.")
	parallel       = flag.Bool("parallel", true, "If true, tests multiple links in parallel.")
	teardownwaitms = flag.Int("teardownwaitms", -1, "Wait in milliseconds after teardown.")
	ocpPipe        = flag.String("ocp_pipe", "/dev/null", "Named pipe or file to stream the OCP Artifacts.")
)

func main() {
	
	flag.Parse()

	if *getVer {
		fmt.Printf("Version:\t%s\n", version)
		fmt.Printf("BuildTime:\t%s\n", buildTime)
		os.Exit(0)
	}

	path, err := os.Getwd()
	if err != nil {
		log.Error(err)
	}
	log.V(0).Infoln("The current working directory is ", path)

	// The config proto is required.
	if *cfgfn == "" {
		log.Exit("Error: -cfgpb flag missing.")
	}
	// Checks that the config proto exists.
	if _, err := os.Stat(*cfgfn); os.IsNotExist(err) {
		log.Exit(err)
	}

	// Reads the PCI config protobuf.
	cfg, err := lt.ReadLinkTrainProto(*cfgfn)
	if err != nil {
		log.Exit(err)
	}

	// Overrides BDF from command line flags.
	if *bus != "" {
		var bdfs []string
		for _, busstr := range strings.Split(*bus, ",") {
			busstr = strings.TrimSpace(busstr)
			if busstr == "" {
				continue
			}
			b, err := strconv.ParseUint(busstr, 0, 8)
			if err != nil {
				log.Exitf("Invalid -bus %q: %v", *bus, err)
			}
			bdfs = append(bdfs, fmt.Sprintf("0000:%02x:00.0", b))
		}
		if err := lt.OverrideUSPBDFs(cfg, bdfs); err != nil {
			log.Exitf("Invalid -bus %q: %v", *bus, err)
		}
	}

	if *bdf != "" {
		if err := lt.OverrideUSPBDFs(cfg, strings.Split(*bdf, ",")); err != nil {
			log.Exitf("Invalid -bdf %q: %v", *bdf, err)
		}
	}

	// Overrides method from command line flags.
	switch *method {
	case "retrain":
		cfg.Method = pb.LinkTrain_M_RETRAIN_DEFAULT
		log.V(0).Infoln("cfgpb.method overridden to ", pb.LinkTrain_M_RETRAIN_DEFAULT.String())
	case "retrain_with_eq":
		cfg.Method = pb.LinkTrain_M_RETRAIN_WITH_EQ
		log.V(0).Infoln("cfgpb.method overridden to ", pb.LinkTrain_M_RETRAIN_WITH_EQ.String())
	case "sbr":
		cfg.Method = pb.LinkTrain_M_SBR
		log.V(0).Infoln("cfgpb.method overridden to ", pb.LinkTrain_M_SBR.String())
	case "reenable":
		cfg.Method = pb.LinkTrain_M_REENABLE
		log.V(0).Infoln("cfgpb.method overridden to ", pb.LinkTrain_M_REENABLE.String())
	case "speed_step":
		cfg.Method = pb.LinkTrain_M_SPEED_STEP
		log.V(0).Infoln("cfgpb.method overridden to ", pb.LinkTrain_M_SPEED_STEP.String())
	case "": // The method flag is not set.
	default:
		log.Exit("Unknown method: ", *method, "; expecting retrain, retrain_with_eq, sbr, reenable, or speed_step.")
	}
	// The speed_step parameters of a spec written for M_SPEED_STEP would fail validation under the
	// method that overrides it.
	if *method != "" && cfg.GetMethod() != pb.LinkTrain_M_SPEED_STEP {
		cfg.SpeedStep = nil
	}

	// Overrides iterations from command line flags.
	if *iterations > 0 {
		iteration := int32(*iterations)
		cfg.Iterations = iteration
	}

	// Sets parallel to the flag value only when it's specified.
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "parallel" {
			cfg.Parallel = parallel
		}
	})

	// Sets Teardownwaitms to the flag value only when it's specified.
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "teardownwaitms" {
			lt.Teardownwait = time.Duration(*teardownwaitms) * time.Millisecond
		}
	})

	// If the file exists, it's assumed to be a named pipe to append in. Otherwise, it's a file to
	// create and dump into.
	if f, err := os.OpenFile(*ocpPipe, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0777); err != nil {
		log.Fatalf("error opening the ocp_pipe: %s %v", *ocpPipe, err)
	} else {
		lt.OcpInit(f, fmt.Sprintf("pcie_ltt_%s", strings.TrimPrefix(cfg.GetMethod().String(), "M_")),
			version, fmt.Sprint(os.Args))
	}

	// Runs link training test with cooperative SIGINT/SIGTERM unwind so deferred
	// PCIe register restoration completes before re-raising the signal.
	t := time.Now()
	if err := lt.RunWithSignalUnwind(func() { log.Flush() }, func(ctx context.Context) error {
		log.V(0).InfoContext(ctx, "Starting LinkTrain: t = ", t.String())
		_, err := lt.RunContext(ctx, cfg)
		return err
	}); err != nil {
		log.Exit(err)
	}
	duration := time.Since(t)
	log.V(0).Infoln("LinkTrain Done: duration = ", duration.String())

	if err := lt.WriteResultPbtxt(*resfn); err != nil {
		log.Exit(err)
	}
}
