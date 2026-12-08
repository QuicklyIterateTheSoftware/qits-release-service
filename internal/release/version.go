package release

import (
	"fmt"
	"regexp"
	"strconv"
	"time"
)

// Stamp is the release version of a release made at t: YYYY.MDD.HMMSS in
// UTC, each part a plain number with no leading zero (Java
// VersionStamp.java:73-83). 2026-07-31 09:30:59 is 2026.731.93059, and
// 2026-01-01 00:00:00 is 2026.101.0. The tag is the version itself.
func Stamp(t time.Time) string {
	t = t.UTC()
	return fmt.Sprintf("%d.%d.%d", t.Year(), int(t.Month())*100+t.Day(), t.Hour()*10000+t.Minute()*100+t.Second())
}

// stampRule is a version Stamp makes.
var stampRule = regexp.MustCompile(`^([1-9][0-9]{3})\.([1-9][0-9]{2,3})\.(0|[1-9][0-9]{0,5})$`)

// GoVersion is the Go module version of a release version (owner ruling
// 2026-12-04, the CLI's GoVersion.java): v0.YYYYMMDD.HMMSS, month and day
// two digits each, the time unpadded. 2026.1204.81632 is v0.20261204.81632.
func GoVersion(version string) (string, error) {
	m := stampRule.FindStringSubmatch(version)
	if m == nil {
		return "", fmt.Errorf("%q is not a release version (YYYY.MDD.HMMSS)", version)
	}
	md, _ := strconv.Atoi(m[2])
	month, day := md/100, md%100
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return "", fmt.Errorf("%q names no month and day", version)
	}
	return fmt.Sprintf("v0.%s%02d%02d.%s", m[1], month, day, m[3]), nil
}

// TimeOf is the moment a version was stamped at, the inverse of Stamp: a
// stored version re-made into the same plan. false when version is no
// stamp of a real moment.
func TimeOf(version string) (time.Time, bool) {
	m := stampRule.FindStringSubmatch(version)
	if m == nil {
		return time.Time{}, false
	}
	year, _ := strconv.Atoi(m[1])
	md, _ := strconv.Atoi(m[2])
	hms, _ := strconv.Atoi(m[3])
	t := time.Date(year, time.Month(md/100), md%100, hms/10000, hms/100%100, hms%100, 0, time.UTC)
	return t, Stamp(t) == version
}
