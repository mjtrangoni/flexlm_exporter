// Copyright 2017 Mario Trangoni
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package collector

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mjtrangoni/flexlm_exporter/config"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/promslog"
)

const (
	lmutilOutputEnv   = "FLEXLM_TEST_LMUTIL_OUTPUT"
	testLicenseName   = "Vendor Sim"
	featureUsersName  = "flexlm_feature_used_users"
	testCheckoutStart = "Fri 9/25 11:44"
)

// TestMain lets the test binary stand in for lmutil on every platform.
func TestMain(m *testing.M) {
	output, stub := os.LookupEnv(lmutilOutputEnv)
	if stub && len(os.Args) > 1 && os.Args[1] == "lmstat" {
		if slices.Contains(os.Args[2:], "-v") {
			output = "lmstat v11.19.7 build 1 x64_lsb\n"
		}

		if _, err := fmt.Print(output); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		return
	}

	m.Run()
}

func gatherLmstatMetrics(t *testing.T, output string, monitorVersions bool) map[string]map[string]float64 {
	t.Helper()

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv(lmutilOutputEnv, output)

	oldPath, oldConfig := *lmutilPath, LicenseConfig

	t.Cleanup(func() {
		*lmutilPath = oldPath
		LicenseConfig = oldConfig
	})

	*lmutilPath = executable
	LicenseConfig = config.Configuration{Licenses: []config.License{{
		Name:            testLicenseName,
		LicenseServer:   "1717@SERVER1",
		MonitorUsers:    true,
		MonitorVersions: monitorVersions,
	}}}

	logger := promslog.New(&promslog.Config{})

	c, err := NewLmstatCollector(logger)
	if err != nil {
		t.Fatal(err)
	}

	reg := prometheus.NewRegistry()
	if err := reg.Register(FlexlmCollector{Collectors: map[string]Collector{"lmstat": c}, logger: logger}); err != nil {
		t.Fatal(err)
	}

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather() failed: %v", err)
	}

	got := make(map[string]map[string]float64, len(families))
	for _, family := range families {
		series := make(map[string]float64, len(family.GetMetric()))
		for _, metric := range family.GetMetric() {
			labels := make([]string, 0, len(metric.GetLabel()))
			for _, label := range metric.GetLabel() {
				labels = append(labels, label.GetName()+"="+label.GetValue())
			}

			slices.Sort(labels)
			series[strings.Join(labels, ",")] = metric.GetGauge().GetValue()
		}

		got[family.GetName()] = series
	}

	return got
}

func userSeriesLabels(feature, since, user string) string {
	return "app=" + testLicenseName + ",name=" + feature + ",since=" + since + ",user=" + user
}

func TestGatherDuplicateUserLabels(t *testing.T) {
	const featureName = "msimhdlsim"

	data, err := os.ReadFile("fixtures/lmstat_app8.txt")
	if err != nil {
		t.Fatal(err)
	}

	output := string(data)
	logger := promslog.New(&promslog.Config{})
	since := strconv.FormatInt(convertLmstatTimeToUnixTime(testCheckoutStart, logger).Unix(), 10)
	laterSince := strconv.FormatInt(convertLmstatTimeToUnixTime("Fri 9/25 11:45", logger).Unix(), 10)
	firstUser := userSeriesLabels(featureName, since, testUser1)
	laterUser := userSeriesLabels(featureName, laterSince, testUser1)
	secondUser := userSeriesLabels(featureName, since, testUser2)

	for _, test := range []struct {
		name            string
		monitorVersions bool
		want            map[string]float64
	}{
		{
			name: "versions disabled",
			want: map[string]float64{firstUser: 3, laterUser: 1, secondUser: 1},
		},
		{
			name:            "versions enabled",
			monitorVersions: true,
			want: map[string]float64{
				firstUser + ",version=(v2026.02)":  2,
				firstUser + ",version=(v2029.01)":  1,
				laterUser + ",version=(v2026.03)":  1,
				secondUser + ",version=(v2029.01)": 1,
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := gatherLmstatMetrics(t, output, test.monitorVersions)[featureUsersName]
			if !maps.Equal(got, test.want) {
				t.Errorf("%s series: got %v, want %v", featureUsersName, got, test.want)
			}
		})
	}
}

func TestGatherQueuedWithPID(t *testing.T) {
	const feature = "demo"

	status := strings.Join([]string{
		"Users of demo:  (Total of 2 licenses issued;  Total of 2 licenses in use)",
		"  floating license",
		"    user1 host-01 _1001 2029.01 (v2029.01) (SERVER1/1717 50001), start " + testCheckoutStart + ", PID: 1001 ",
		"    user2 host-02 _1002 2029.01 (v2029.01) (SERVER1/1717 50002), start " + testCheckoutStart + ", PID: 1002 ",
		"    user1 host-03 _1003 2029.01 (v2029.01) (SERVER1/1717 50003) queued for 1 license, PID: 1003 ",
		"    user1 host-03 _1004 2029.01 (v2029.01) (SERVER1/1717 50004) queued for 2 licenses, PID: 1004 ",
	}, "\n")

	logger := promslog.New(&promslog.Config{})
	since := strconv.FormatInt(convertLmstatTimeToUnixTime(testCheckoutStart, logger).Unix(), 10)
	wantUsage := map[string]float64{"app=" + testLicenseName + ",name=" + feature + ",type=floating": 5}

	for _, test := range []struct {
		name            string
		monitorVersions bool
		versionLabel    string
	}{
		{name: "versions disabled"},
		{name: "versions enabled", monitorVersions: true, versionLabel: ",version=(v2029.01)"},
	} {
		t.Run(test.name, func(t *testing.T) {
			metrics := gatherLmstatMetrics(t, status, test.monitorVersions)
			if got := metrics["flexlm_feature_used"]; !maps.Equal(got, wantUsage) {
				t.Errorf("feature usage: got %v, want %v", got, wantUsage)
			}

			wantUsers := map[string]float64{
				userSeriesLabels(feature, since, testUser1) + test.versionLabel: 4,
				userSeriesLabels(feature, since, testUser2) + test.versionLabel: 1,
			}
			if got := metrics[featureUsersName]; !maps.Equal(got, wantUsers) {
				t.Errorf("%s series: got %v, want %v", featureUsersName, got, wantUsers)
			}
		})
	}
}

func TestGatherUnattributedCheckout(t *testing.T) {
	status := strings.Join([]string{
		"Users of demo:  (Total of 8 licenses issued;  Total of 5 licenses in use)",
		"  floating license",
		"    user1 host-01 display (v1.0) (SERVER1/1717 50001), start " + testCheckoutStart,
		"    user2 client::1 (v1.0) (SERVER1/1717 50002), start " + testCheckoutStart + ", 4 licenses, PID: 100001 ",
	}, "\n")

	metrics := gatherLmstatMetrics(t, status, false)

	wantUsage := map[string]float64{"app=" + testLicenseName + ",name=demo,type=floating": 5}
	if got := metrics["flexlm_feature_used"]; !maps.Equal(got, wantUsage) {
		t.Errorf("feature usage: got %v, want %v", got, wantUsage)
	}

	logger := promslog.New(&promslog.Config{})
	since := strconv.FormatInt(convertLmstatTimeToUnixTime(testCheckoutStart, logger).Unix(), 10)

	wantUsers := map[string]float64{userSeriesLabels("demo", since, testUser1): 1}
	if got := metrics[featureUsersName]; !maps.Equal(got, wantUsers) {
		t.Errorf("%s series: got %v, want %v", featureUsersName, got, wantUsers)
	}
}
