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
	"bytes"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/common/promslog"
)

const (
	testLicenseSource = "27000@host1"
	testLmstatCmd     = "lmstat"
	testFeature1      = "feature1"
	testFeature2      = "feature2"
	testFeature3      = "feature3"
)

// fakeLmutil serves `lmstat -f <feature>` calls from fixtures/lmstat_f_<feature>.txt
// and records every call it receives.
type fakeLmutil struct {
	calls   [][]string
	failFor string
}

func (f *fakeLmutil) run(args ...string) ([]byte, error) {
	f.calls = append(f.calls, args)

	if len(args) != 4 || args[0] != testLmstatCmd || args[1] != "-c" || args[2] != testLicenseSource {
		return nil, errors.New("unexpected arguments: " + strings.Join(args, " "))
	}

	switch args[3] {
	case "-a":
		return os.ReadFile(testParseLmstatLicenseInfo1)
	default:
		return nil, errors.New("unexpected flag: " + args[3])
	}
}

func (f *fakeLmutil) runFeature(args ...string) ([]byte, error) {
	f.calls = append(f.calls, args)

	if len(args) != 5 || args[0] != testLmstatCmd || args[1] != "-c" ||
		args[2] != testLicenseSource || args[3] != "-f" {
		return nil, errors.New("unexpected arguments: " + strings.Join(args, " "))
	}

	if args[4] == f.failFor {
		return nil, errors.New("lmutil failed")
	}

	return os.ReadFile("fixtures/lmstat_f_" + args[4] + ".txt")
}

func TestSplitFeatureList(t *testing.T) {
	t.Parallel()

	tests := map[string][]string{
		"":                           nil,
		" , ":                        nil,
		testFeature1:                 {testFeature1},
		"feature1,feature2":          {testFeature1, testFeature2},
		" feature1 , feature2,,":     {testFeature1, testFeature2},
		"feature1,feature2,feature1": {testFeature1, testFeature2},
	}

	for in, want := range tests {
		if got := splitFeatureList(in); !slices.Equal(got, want) {
			t.Errorf("splitFeatureList(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestQueryLmstatAllFeatures(t *testing.T) {
	t.Parallel()

	fake := &fakeLmutil{}

	out, err := queryLmstat(fake.run, testLicenseSource, nil)
	if err != nil {
		t.Fatal(err)
	}

	want, err := os.ReadFile(testParseLmstatLicenseInfo1)
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(out, want) {
		t.Fatal("queryLmstat without features did not return the `lmstat -a` output unchanged")
	}

	if len(fake.calls) != 1 {
		t.Fatalf("expected a single lmstat call, got %d: %q", len(fake.calls), fake.calls)
	}
}

func TestQueryLmstatSpecificFeatures(t *testing.T) {
	t.Parallel()

	fake := &fakeLmutil{}
	requested := []string{testFeature1, testFeature2, testFeature3, "missing"}

	out, err := queryLmstat(fake.runFeature, testLicenseSource, requested)
	if err != nil {
		t.Fatal(err)
	}

	if len(fake.calls) != len(requested) {
		t.Fatalf("expected %d lmstat calls, got %d: %q", len(requested), len(fake.calls), fake.calls)
	}

	for i, feature := range requested {
		if got := fake.calls[i][4]; got != feature {
			t.Fatalf("call %d queried %q, want %q", i, got, feature)
		}
	}

	// The header (server and vendor status) must appear exactly once.
	if n := strings.Count(string(out), "License server status:"); n != 1 {
		t.Fatalf("merged output has %d server status headers, want 1", n)
	}

	lines, err := splitOutput(out)
	if err != nil {
		t.Fatal(err)
	}

	servers := parseLmstatLicenseInfoServer(lines)
	if len(servers) != 1 || !servers["host1"].status || !servers["host1"].master {
		t.Fatalf("unexpected server info: %+v", servers)
	}

	vendors := parseLmstatLicenseInfoVendor(lines)
	if len(vendors) != 1 || !vendors["VENDOR1"].status {
		t.Fatalf("unexpected vendor info: %+v", vendors)
	}

	logger := promslog.New(&promslog.Config{})
	features, licUsersByFeature, _, _ := parseLmstatLicenseInfoFeature(lines, logger)

	want := map[string]struct{ issued, used float64 }{
		testFeature1: {1, 1},
		// 3 in use plus 2 queued.
		testFeature2: {3, 5},
		testFeature3: {2, 0},
	}

	if len(features) != len(want) {
		t.Fatalf("parsed %d features, want %d: %v", len(features), len(want), features)
	}

	for name, w := range want {
		info, ok := features[name]
		if !ok {
			t.Fatalf("feature %s missing from merged output", name)
		}

		if info.issued != w.issued || info.used != w.used {
			t.Fatalf("%s: issued=%v used=%v, want issued=%v used=%v",
				name, info.issued, info.used, w.issued, w.used)
		}
	}

	if _, ok := licUsersByFeature[testFeature1]["user1"]; !ok {
		t.Fatalf("user1 missing from feature1 users: %v", licUsersByFeature[testFeature1])
	}

	if len(licUsersByFeature[testFeature2]) == 0 {
		t.Fatalf("feature2 users missing from merged output")
	}
}

func TestQueryLmstatSpecificFeaturesError(t *testing.T) {
	t.Parallel()

	fake := &fakeLmutil{failFor: testFeature2}

	if _, err := queryLmstat(fake.runFeature, testLicenseSource,
		[]string{testFeature1, testFeature2, testFeature3}); err == nil {
		t.Fatal("expected an error when one feature query fails")
	}
}
