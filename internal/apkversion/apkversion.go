// Package apkversion is an Android app's versionCode, derived from its
// release version (epic qits-2397, qits-4177). The android-app archetype
// stamps the APK with it and the publish step sends the same number to the
// apk store, so both read it from here: whole minutes from Epoch to the time
// the release's calendar version names.
package apkversion

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Env is the variable a step may set to the versionCode it stamped. The
// publish step reads it first and falls back to FromCalver.
const Env = "QITS_APK_VERSION_CODE"

// Epoch is versionCode 0: 2026-01-01T00:00Z.
var Epoch = time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

// Max is the largest versionCode Google Play and the platform accept.
const Max = 2100000000

var (
	calver = regexp.MustCompile(`^([0-9]{4})\.([0-9]{3,4})\.([0-9]{1,6})$`)
	code   = regexp.MustCompile(`^[1-9][0-9]{0,9}$`)
)

// TimeOf is the UTC time a release version YYYY.MMDD.HHMMSS names (MMDD and
// HHMMSS written without leading zeros, as the platform cuts them:
// 2026.919.40352 is 2026-09-19T04:03:52Z).
func TimeOf(version string) (time.Time, error) {
	m := calver.FindStringSubmatch(version)
	if m == nil {
		return time.Time{}, fmt.Errorf("%q is no release version YYYY.MMDD.HHMMSS", version)
	}
	year, _ := strconv.Atoi(m[1])
	mmdd, _ := strconv.Atoi(m[2])
	hms, _ := strconv.Atoi(m[3])
	month, day := mmdd/100, mmdd%100
	hour, minute, second := hms/10000, hms/100%100, hms%100
	t := time.Date(year, time.Month(month), day, hour, minute, second, 0, time.UTC)
	if strings.HasPrefix(m[2], "0") || strings.HasPrefix(m[3], "0") && m[3] != "0" ||
		t.Year() != year || int(t.Month()) != month || t.Day() != day || t.Hour() != hour || t.Minute() != minute || t.Second() != second {
		return time.Time{}, fmt.Errorf("%q names no time", version)
	}
	return t, nil
}

// FromCalver is the versionCode of a release version: whole minutes from
// Epoch to the time it names. A version at or before Epoch has none.
func FromCalver(version string) (int64, error) {
	t, err := TimeOf(version)
	if err != nil {
		return 0, err
	}
	minutes := int64(t.Sub(Epoch) / time.Minute)
	if minutes < 1 || minutes > Max {
		return 0, fmt.Errorf("%q is outside the versionCode range (1 to %d minutes after %s)", version, Max, Epoch.Format(time.RFC3339))
	}
	return minutes, nil
}

// Of is the versionCode of version: Env when getenv sets it, else
// FromCalver. A set Env that is not a positive integer up to Max is an
// error, never ignored.
func Of(getenv func(string) string, version string) (int64, error) {
	raw := strings.TrimSpace(getenv(Env))
	if raw == "" {
		return FromCalver(version)
	}
	if !code.MatchString(raw) {
		return 0, fmt.Errorf("%s=%q is no positive integer", Env, raw)
	}
	n, _ := strconv.ParseInt(raw, 10, 64)
	if n > Max {
		return 0, errors.New(Env + " is above the largest versionCode " + strconv.Itoa(Max))
	}
	return n, nil
}
