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
	"bufio"
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mjtrangoni/flexlm_exporter/config"
	"github.com/prometheus/client_golang/prometheus"
)

type lmstatCollector struct {
	lmstatInfo                     *prometheus.Desc
	lmstatServerStatus             *prometheus.Desc
	lmstatVendorStatus             *prometheus.Desc
	lmstatFeatureUsed              *prometheus.Desc
	lmstatFeatureUsedUsers         *prometheus.Desc
	lmstatFeatureUsedUsersVersions *prometheus.Desc
	lmstatFeatureReservGroups      *prometheus.Desc
	lmstatFeatureReservHost        *prometheus.Desc
	lmstatFeatureIssued            *prometheus.Desc
	logger                         *slog.Logger
}

// LicenseConfig is going to be read once in main, and then used here.
var LicenseConfig config.Configuration

const (
	notFound = "not found"
)

func init() {
	registerCollector("lmstat", defaultEnabled, NewLmstatCollector)
}

// NewLmstatCollector returns a new Collector exposing lmstat license stats.
func NewLmstatCollector(logger *slog.Logger) (Collector, error) {
	return &lmstatCollector{
		lmstatInfo: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "lmstat", "info"),
			"A metric with a constant '1' value labeled by arch, build and version of the lmstat tool.",
			[]string{"arch", "build", versionString}, nil,
		),
		lmstatServerStatus: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "server", "status"),
			"License server status labeled by app, fqdn, master, port and version of the license.",
			[]string{appString, "fqdn", "master", "port", versionString}, nil,
		),
		lmstatVendorStatus: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "vendor", "status"),
			"License vendor status labeled by app, name and version of the license.",
			[]string{appString, nameString, versionString}, nil,
		),
		lmstatFeatureUsed: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "feature", "used"),
			"License feature used labeled by app, feature name and license type of the license.",
			[]string{appString, nameString, "type"}, nil,
		),
		lmstatFeatureUsedUsers: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "feature", "used_users"),
			"License feature used by user labeled by app, feature name and "+
				"username of the license.", []string{appString, nameString, "user", "since"}, nil,
		),
		lmstatFeatureUsedUsersVersions: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "feature", "used_users"),
			"License feature used by user labeled by app, feature name, "+
				"username of the license and version.", []string{appString, nameString, "user", "since", versionString}, nil,
		),
		lmstatFeatureReservGroups: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "feature", "reserved_groups"),
			"License feature reserved by group labeled by app, feature name "+
				"and group name of the license.", []string{appString, nameString, "group"},
			nil,
		),
		lmstatFeatureReservHost: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "feature", "reserved_host"),
			"License feature reserved by host labeled by app, feature name "+
				"and host name of the license.", []string{appString, nameString, "host"},
			nil,
		),
		lmstatFeatureIssued: prometheus.NewDesc(
			prometheus.BuildFQName(namespace, "feature", "issued"),
			"License feature issued labeled by app, feature name and license type of the license.",
			[]string{appString, nameString, "type"}, nil,
		),
		logger: logger,
	}, nil
}

// Update calls (*lmstatCollector).getLmStat to get the platform specific
// memory metrics.
func (c *lmstatCollector) Update(ch chan<- prometheus.Metric) error {
	err := c.getLmstatInfo(ch)
	if err != nil {
		return fmt.Errorf("couldn't get lmstat version information: %w", err)
	}

	err = c.getLmstatLicensesInfo(ch)
	if err != nil {
		return fmt.Errorf("couldn't get licenses information: %w", err)
	}

	return nil
}

// contains check if an array contains a string.
func contains(slice []string, item string) bool {
	set := make(map[string]struct{}, len(slice))
	for _, s := range slice {
		set[s] = struct{}{}
	}

	_, ok := set[item]

	return ok
}

// splitFeatureList splits a comma separated list of features, trimming
// whitespace and dropping empty and duplicate entries.
func splitFeatureList(list string) []string {
	var features []string

	for feature := range strings.SplitSeq(list, ",") {
		feature = strings.TrimSpace(feature)
		if feature != "" && !slices.Contains(features, feature) {
			features = append(features, feature)
		}
	}

	return features
}

// lmutilRunner executes lmutil with the given arguments and returns its output.
type lmutilRunner func(args ...string) ([]byte, error)

// queryLmstat returns the lmstat output for a license source. Without
// features it runs `lmstat -a`. Otherwise it runs `lmstat -f` once per feature
// (lmstat honors a single -f per call), which is much cheaper on servers
// with many features, and merges the outputs into the shape of `lmstat -a`:
// the server and vendor status header of the first call, followed by the
// usage section of every feature.
func queryLmstat(run lmutilRunner, source string, features []string) ([]byte, error) {
	if len(features) == 0 {
		return run("lmstat", "-c", source, "-a")
	}

	var merged bytes.Buffer

	for i, feature := range features {
		out, err := run("lmstat", "-c", source, "-f", feature)
		if err != nil {
			return nil, err
		}

		if i > 0 {
			out = featureUsageSection(out)
		}

		merged.Write(out)

		if len(out) > 0 && out[len(out)-1] != '\n' {
			merged.WriteByte('\n')
		}
	}

	return merged.Bytes(), nil
}

// featureUsageSection returns the part of an `lmstat -f` output starting at
// its "Users of" line, or nil if the feature is not served.
func featureUsageSection(out []byte) []byte {
	if bytes.HasPrefix(out, []byte("Users of ")) {
		return out
	}

	if idx := bytes.Index(out, []byte("\nUsers of ")); idx >= 0 {
		return out[idx+1:]
	}

	return nil
}

// execute lmutil utility.
func lmutilOutput(logger *slog.Logger, args ...string) ([]byte, error) {
	_, err := os.Stat(*lmutilPath)
	if os.IsNotExist(err) {
		logger.Error("err", *lmutilPath, "missing")
		os.Exit(1)
	}

	ctx := context.Background()
	cmd := exec.CommandContext(ctx, *lmutilPath, args...)
	// Disable localization for parsing.
	cmd.Env = append(os.Environ(), "LANG=C")

	out, err := cmd.Output()
	if err != nil {
		// convert error to strings
		errorToString := errorDescriptionString[err.Error()]
		if errorToString != "" {
			return nil, fmt.Errorf("error while calling '%s %s': %w:'%s'", *lmutilPath,
				strings.Join(args, " "), err, errorToString)
		}

		return nil, fmt.Errorf("error while calling '%s %s': %w:'unknown error'",
			*lmutilPath, strings.Join(args, " "), err)
	}

	return out, nil
}

// splitOutput splits the lmutil output into lines and removes comments.
func splitOutput(lmutilOutput []byte) ([][]string, error) {
	scanner := bufio.NewScanner(bytes.NewReader(lmutilOutput))
	scanner.Split(bufio.ScanLines)

	var result [][]string

	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "#") {
			continue
		}

		if strings.Contains(line, "|") {
			line = strings.ReplaceAll(line, "|", "Ž")
		}

		result = append(result, strings.Split(line, "Ž"))
	}

	if err := scanner.Err(); err != nil {
		return result, fmt.Errorf("could not parse lmutil output: %w", err)
	}

	return result, nil
}

// parseLmstatVersion parses the lmstat version information.
func parseLmstatVersion(outStr [][]string) lmstatInformation {
	for _, line := range outStr {
		lineJoined := strings.Join(line, "")
		if lmutilVersionRegex.MatchString(lineJoined) {
			names := lmutilVersionRegex.SubexpNames()
			matches := lmutilVersionRegex.FindAllStringSubmatch(lineJoined, -1)[0]

			md := map[string]string{}
			for i, n := range matches {
				md[names[i]] = n
			}

			return lmstatInformation{
				arch:    md["arch"],
				build:   md["build"],
				version: md[versionString],
			}
		}
	}

	return lmstatInformation{arch: notFound, build: notFound, version: notFound}
}

func parseLmstatLicenseInfoServer(outStr [][]string) map[string]*server {
	servers := make(map[string]*server)

	for _, line := range outStr {
		lineJoined := strings.Join(line, "")
		if lmutilLicenseServersRegex.MatchString(lineJoined) {
			matches := lmutilLicenseServersRegex.FindStringSubmatch(lineJoined)[1]
			for portServer := range strings.SplitSeq(matches, ",") {
				fqdn := strings.ToLower(strings.Split(portServer, "@")[1])
				servers[strings.Split(fqdn, ".")[0]] = &server{
					fqdn: fqdn, port: strings.Split(portServer, "@")[0],
				}
			}
		} else if lmutilLicenseServerStatusRegex.MatchString(lineJoined) {
			matches := lmutilLicenseServerStatusRegex.FindStringSubmatch(lineJoined)
			servers[strings.ToLower(strings.Split(matches[1], ".")[0])].version = matches[4]

			if matches[2] == upString {
				servers[strings.ToLower(strings.Split(matches[1], ".")[0])].status = true
			}

			if matches[3] == " (MASTER)" {
				servers[strings.ToLower(strings.Split(matches[1], ".")[0])].master = true
			}
		}
	}

	return servers
}

func parseLmstatLicenseInfoVendor(outStr [][]string) map[string]*vendor {
	vendors := make(map[string]*vendor)

	for _, line := range outStr {
		lineJoined := strings.Join(line, "")
		if lmutilLicenseVendorStatusRegex.MatchString(lineJoined) {
			matches := lmutilLicenseVendorStatusRegex.FindStringSubmatch(lineJoined)
			if matches[2] == upString {
				vendors[matches[1]] = &vendor{
					status: true, version: matches[3],
				}
			} else {
				vendors[matches[1]] = &vendor{
					status: false, version: matches[3],
				}
			}
		}
	}

	return vendors
}

func parseLmstatLicenseInfoFeature(outStr [][]string, logger *slog.Logger) (features map[string]*feature,
	licUsersByFeature map[string]map[string][]*featureUserUsed, reservGroupByFeature map[string]map[string]float64,
	reservHostByFeature map[string]map[string]float64) {
	features = make(map[string]*feature)
	licUsersByFeature = make(map[string]map[string][]*featureUserUsed)
	reservGroupByFeature = make(map[string]map[string]float64)
	reservHostByFeature = make(map[string]map[string]float64)

	var (
		// featureName saved here as index for the user and reservation information.
		featureName        string
		currentLicenseType string
	)

	for _, line := range outStr {
		lineJoined := strings.Join(line, "")

		switch {
		case lmutilLicenseFeatureUsageRegex.MatchString(lineJoined):
			matches := lmutilLicenseFeatureUsageRegex.FindStringSubmatch(lineJoined)

			issued, err := strconv.Atoi(matches[2])
			if err != nil {
				logger.Error("err", "could not convert", matches[2], "to integer:", err)
			}

			featureName = matches[1]
			currentLicenseType = licenseTypeFloating

			used, err := strconv.Atoi(matches[3])
			if err != nil {
				logger.Error("err", "could not convert", matches[3], "to integer:", err)
			}

			features[featureName] = &feature{
				issued:      float64(issued),
				used:        float64(used),
				licenseType: licenseTypeFloating,
				usedByType:  map[string]float64{},
			}
		case lmutilLicenseFeatureUsageNodeLockedRegex.MatchString(lineJoined):
			matches := lmutilLicenseFeatureUsageNodeLockedRegex.FindStringSubmatch(lineJoined)
			featureName = matches[1]
			currentLicenseType = licenseTypeNodeLocked
			features[featureName] = &feature{
				licenseType: licenseTypeNodeLocked,
				usedByType:  map[string]float64{},
			}
		case lmutilLicenseFeatureTypeRegex.MatchString(lineJoined):
			if featureName != "" && features[featureName] != nil {
				matches := reSubMatchMap(lmutilLicenseFeatureTypeRegex, lineJoined)
				if matches["type"] == "uncounted nodelocked" || matches["type"] == "nodelocked" {
					currentLicenseType = licenseTypeNodeLocked
				} else {
					currentLicenseType = matches["type"]
				}
				// We keep info.licenseType as the last seen type for defaults, but usedByType handles metrics
				features[featureName].licenseType = currentLicenseType
			}
		case lmutilLicenseFeatureUsageUserRegex.MatchString(lineJoined):
			matches := reSubMatchMap(lmutilLicenseFeatureUsageUserRegex, lineJoined)

			// A repeated version can occupy the display capture and push the
			// hostname into the user capture. Parse it as a separate field.
			if matches["ver"] == "(v"+matches["display"]+")" {
				withBareVersion := reSubMatchMap(lmutilLicenseFeatureUsageUserWithBareVersionRegex, lineJoined)
				if strings.TrimSpace(withBareVersion["user"]) != "" {
					matches = withBareVersion
				}
			}

			username := matches["user"]

			if strings.TrimSpace(username) == "" {
				logger.Debug("trying lmstat checkout format without a display", "line", lineJoined)

				fallback := reSubMatchMap(lmutilLicenseFeatureUsageUser2Regex, lineJoined)
				username = fallback["user"]

				// The first match still gives us the seat count if the fallback misses.
				if strings.TrimSpace(username) != "" {
					matches = fallback
				}
			}

			licUsed := 1.0

			if count := matches["licenses"]; count != "" {
				seats, err := strconv.Atoi(count)
				if err != nil {
					logger.Error("err", "could not convert", count, "to integer:", err)
				}

				licUsed = float64(seats)
			}

			if info := features[featureName]; info != nil {
				info.usedByType[currentLicenseType] += licUsed
			}

			if strings.TrimSpace(username) == "" {
				continue
			}

			if licUsersByFeature[featureName] == nil {
				licUsersByFeature[featureName] = map[string][]*featureUserUsed{}
			}

			version := matches["ver"]
			userUsage := licUsersByFeature[featureName][username]

			var checkout *featureUserUsed

			for _, usage := range userUsage {
				if usage.version == version {
					checkout = usage
					break
				}
			}

			if checkout == nil {
				unixSince := convertLmstatTimeToUnixTime(matches["since"], logger).Unix()
				checkout = &featureUserUsed{version: version, since: strconv.FormatInt(unixSince, 10)}
				licUsersByFeature[featureName][username] = append(userUsage, checkout)
			}

			checkout.num += licUsed
		case lmutilLicenseFeatureUsageUserQueuedRegex.MatchString(lineJoined):
			// Queued license lines look like regular user lines but end with
			// "queued for N license" instead of a "start" timestamp. We only
			// care about the username, feature version and queued count here.
			//
			// Assumptions for simplicity:
			//   * Every feature with queued licenses also has at least one
			//     non-queued "used" license line.
			//   * At least one such "used" line appears before any queued line
			//     for that feature.
			//
			// This means the summary case above has already initialized
			// features[featureName] with the "in use" count, so we only need to
			// add the queued licenses on top of that here.
			if licUsersByFeature[featureName] == nil {
				licUsersByFeature[featureName] = map[string][]*featureUserUsed{}
			}

			matches := reSubMatchMap(lmutilLicenseFeatureUsageUserQueuedRegex, lineJoined)
			username := matches["user"]

			if matches["ver"] != "" {
				var found = -1

				for i := range licUsersByFeature[featureName][username] {
					if licUsersByFeature[featureName][username][i].version == matches["ver"] {
						found = i
					}
				}

				if found < 0 {
					// Queued entries do not provide a start time; use a synthetic
					// "since" value so queued licenses are still visible in
					// flexlm_feature_used_users while keeping the label set stable.
					sinceString := strconv.FormatInt(time.Now().Unix(), 10)
					licUsersByFeature[featureName][username] = append(
						licUsersByFeature[featureName][username],
						&featureUserUsed{num: 0, version: matches["ver"], since: sinceString})
				}
			}

			if matches["licenses"] != "" {
				licQueued, err := strconv.Atoi(matches["licenses"])
				if err != nil {
					logger.Error("err", "could not convert", matches["licenses"], "to integer:", err)
				}

				for i := range licUsersByFeature[featureName][username] {
					if licUsersByFeature[featureName][username][i].version == matches["ver"] {
						licUsersByFeature[featureName][username][i].num += float64(licQueued)
					}
				}

				// Add queued licenses on top of the "in use" count so that
				// flexlm_feature_used can exceed flexlm_feature_issued when the
				// server is overloaded.
				features[featureName].used += float64(licQueued)
				features[featureName].usedByType[currentLicenseType] += float64(licQueued)
			}
		case lmutilLicenseFeatureGroupReservRegex.MatchString(lineJoined):
			if reservGroupByFeature[featureName] == nil {
				reservGroupByFeature[featureName] = map[string]float64{}
			}

			matches := lmutilLicenseFeatureGroupReservRegex.FindStringSubmatch(lineJoined)

			groupReserv, err := strconv.Atoi(matches[2])
			if err != nil {
				logger.Error("err", "could not convert", matches[1], "to integer:", err)
			}

			reservGroupByFeature[featureName][matches[4]] = float64(groupReserv)
			if features[featureName] != nil {
				features[featureName].usedByType[currentLicenseType] += float64(groupReserv)
			}
		case lmutilLicenseFeatureHostReservRegex.MatchString(lineJoined):
			if reservHostByFeature[featureName] == nil {
				reservHostByFeature[featureName] = map[string]float64{}
			}

			matches := lmutilLicenseFeatureHostReservRegex.FindStringSubmatch(lineJoined)

			hostReserv, err := strconv.Atoi(matches[2])
			if err != nil {
				logger.Error("err", "could not convert", matches[1], "to integer:", err)
			}

			reservHostByFeature[featureName][matches[4]] = float64(hostReserv)
			if features[featureName] != nil {
				features[featureName].usedByType[currentLicenseType] += float64(hostReserv)
			}
		}
	}

	// Removed the recalculation logic, as we now dynamically populate usedByType
	// for each license block while iterating!

	return features, licUsersByFeature, reservGroupByFeature, reservHostByFeature
}

// getLmstatInfo returns lmstat binary information.
func (c *lmstatCollector) getLmstatInfo(ch chan<- prometheus.Metric) error {
	outBytes, err := lmutilOutput(c.logger, "lmstat", "-v")
	if err != nil {
		return err
	}

	outStr, err := splitOutput(outBytes)
	if err != nil {
		return err
	}

	lmstatInfo := parseLmstatVersion(outStr)

	ch <- prometheus.MustNewConstMetric(c.lmstatInfo, prometheus.GaugeValue, 1.0, lmstatInfo.arch, lmstatInfo.build, lmstatInfo.version)

	return nil
}

// getLmstatLicensesInfo returns lmstat active licenses information.
func (c *lmstatCollector) getLmstatLicensesInfo(ch chan<- prometheus.Metric) error {
	wg := &sync.WaitGroup{}
	defer wg.Wait()

	for _, licenses := range LicenseConfig.Licenses {
		wg.Add(lenghtOne)

		go func(licenses config.License) {
			defer wg.Done()

			if err := c.collect(&licenses, ch); err == nil {
				ch <- prometheus.MustNewConstMetric(scrapeErrorDesc, prometheus.GaugeValue, 0, "lmstat", licenses.Name)
			} else {
				ch <- prometheus.MustNewConstMetric(scrapeErrorDesc, prometheus.GaugeValue, 1, "lmstat", licenses.Name)
			}
		}(licenses)
	}

	return nil
}

func (c *lmstatCollector) collect(licenses *config.License, ch chan<- prometheus.Metric) error {
	var source string

	switch {
	case licenses.LicenseFile != "":
		source = licenses.LicenseFile
	case licenses.LicenseServer != "":
		source = licenses.LicenseServer
	default:
		return fmt.Errorf("couldn't find `license_file` or `license_server` for %v",
			licenses.Name)
	}

	featuresToExclude := splitFeatureList(licenses.FeaturesToExclude)
	featuresToInclude := splitFeatureList(licenses.FeaturesToInclude)

	if len(featuresToExclude) > 0 && len(featuresToInclude) > 0 {
		return fmt.Errorf("%v: can not define `features_to_include` and "+
			"`features_to_exclude` at the same time", licenses.Name)
	}

	// With `features_to_include`, query only those features with `lmstat -f`;
	// otherwise display everything with `lmstat -a`.
	run := func(args ...string) ([]byte, error) {
		return lmutilOutput(c.logger, args...)
	}

	outBytes, err := queryLmstat(run, source, featuresToInclude)
	if err != nil {
		return err
	}

	outStr, err := splitOutput(outBytes)
	if err != nil {
		return err
	}

	servers := parseLmstatLicenseInfoServer(outStr)
	for _, info := range servers {
		if info.status {
			ch <- prometheus.MustNewConstMetric(c.lmstatServerStatus,
				prometheus.GaugeValue, 1.0, licenses.Name, info.fqdn,
				strconv.FormatBool(info.master), info.port, info.version)
		} else {
			ch <- prometheus.MustNewConstMetric(c.lmstatServerStatus,
				prometheus.GaugeValue, 0, licenses.Name, info.fqdn,
				strconv.FormatBool(info.master), info.port, info.version)
		}
	}

	vendors := parseLmstatLicenseInfoVendor(outStr)
	for name, info := range vendors {
		if info.status {
			ch <- prometheus.MustNewConstMetric(c.lmstatVendorStatus,
				prometheus.GaugeValue, 1.0, licenses.Name, name,
				info.version)
		} else {
			ch <- prometheus.MustNewConstMetric(c.lmstatVendorStatus,
				prometheus.GaugeValue, 0, licenses.Name, name, info.version)
		}
	}
	// features
	features, licUsersByFeature, reservGroupByFeature, reservHostByFeature := parseLmstatLicenseInfoFeature(outStr, c.logger)
	for name, info := range features {
		if contains(featuresToExclude, name) {
			continue
		} else if len(featuresToInclude) > 0 &&
			!contains(featuresToInclude, name) {
			continue
		}

		ch <- prometheus.MustNewConstMetric(c.lmstatFeatureIssued,
			prometheus.GaugeValue, info.issued, licenses.Name, name, info.licenseType)

		var sumByType float64
		for _, typeUsed := range info.usedByType {
			sumByType += typeUsed
		}

		if len(info.usedByType) > 0 {
			for lType, typeUsed := range info.usedByType {
				ch <- prometheus.MustNewConstMetric(c.lmstatFeatureUsed,
					prometheus.GaugeValue, typeUsed, licenses.Name, name, lType)
			}

			if info.used > sumByType {
				ch <- prometheus.MustNewConstMetric(c.lmstatFeatureUsed,
					prometheus.GaugeValue, info.used-sumByType, licenses.Name, name, info.licenseType)
			}
		} else {
			ch <- prometheus.MustNewConstMetric(c.lmstatFeatureUsed,
				prometheus.GaugeValue, info.used, licenses.Name, name, info.licenseType)
		}

		if licenses.MonitorUsers && (licUsersByFeature[name] != nil) {
			if licenses.MonitorVersions {
				for username, licused := range licUsersByFeature[name] {
					for i := range licused {
						ch <- prometheus.MustNewConstMetric(
							c.lmstatFeatureUsedUsersVersions, prometheus.GaugeValue,
							licused[i].num, licenses.Name, name, username, licused[i].since, licused[i].version)
					}
				}
			} else {
				for username, licused := range licUsersByFeature[name] {
					// licused holds one entry per client version. This metric
					// carries no version label, so entries that share a start
					// time would otherwise have identical labels. Sum those
					// entries to emit a single series per start time.
					numBySince := make(map[string]float64, len(licused))
					for i := range licused {
						numBySince[licused[i].since] += licused[i].num
					}

					for since, num := range numBySince {
						ch <- prometheus.MustNewConstMetric(
							c.lmstatFeatureUsedUsers, prometheus.GaugeValue,
							num, licenses.Name, name, username, since)
					}
				}
			}
		}

		if licenses.MonitorReservations && (reservGroupByFeature[name] != nil) {
			for group, licreserv := range reservGroupByFeature[name] {
				ch <- prometheus.MustNewConstMetric(
					c.lmstatFeatureReservGroups, prometheus.GaugeValue,
					licreserv, licenses.Name, name, group)
			}
		}

		if licenses.MonitorReservations && (reservHostByFeature[name] != nil) {
			for host, licreserv := range reservHostByFeature[name] {
				ch <- prometheus.MustNewConstMetric(
					c.lmstatFeatureReservHost, prometheus.GaugeValue,
					licreserv, licenses.Name, name, host)
			}
		}
	}

	return nil
}

// from https://stackoverflow.com/a/46202939
func reSubMatchMap(r *regexp.Regexp, str string) map[string]string {
	match := r.FindStringSubmatch(str)
	subMatchMap := make(map[string]string)

	// str may not match r at all; callers fall back between regexes and
	// would otherwise panic here on an index out of range.
	if match == nil {
		return subMatchMap
	}

	for i, name := range r.SubexpNames() {
		if i != 0 {
			subMatchMap[name] = match[i]
		}
	}

	return subMatchMap
}

func convertLmstatTimeToUnixTime(lmtime string, logger *slog.Logger) time.Time {
	matches := reSubMatchMap(lmutilTimeRegex, lmtime)

	// current time and offset (lmstat outputs the time for the current time zone of the server where it is executed)
	ctime := time.Now()
	_, offset := ctime.UTC().Zone()

	closure := func(m map[string]string, year int) time.Time {
		month, _ := strconv.Atoi(m["month"])
		day, _ := strconv.Atoi(m["day"])

		// RFC3339 time string from the lmstat time information
		ltimes := fmt.Sprintf("%v-%02d-%02dT%v:00Z", year, month, day, m["time"])
		ltime, err := time.Parse(time.RFC3339, ltimes)

		// correct the created time (local) to UTC time by subtracting the offset
		ltime = ltime.Add(-time.Duration(offset) * time.Second)

		if err != nil {
			logger.Error("err", "could not convert", ltime, "to unix time:", err)

			// fallback, just return the current time in case of errors
			return ctime
		}

		return ltime
	}

	unixtime := closure(matches, ctime.Year())

	// if the created unixtime > current time, then the year is wrong, and we just subtract 1 year here. This is a guess
	// and not necessarily correct, but lmstat does not provide any information about the year
	if unixtime.After(ctime) {
		unixtime = closure(matches, ctime.Year()-1)
	}

	return unixtime
}
