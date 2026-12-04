package service

import (
	"crypto/rand"
	"math/big"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/CMSgov/bcda-app/bcda/constants"
	"github.com/CMSgov/bcda-app/conf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoadConfig verifies the configuration reference by BCDA_API_CONFIG_PATH
// can be loaded properly
func TestLoadConfig(t *testing.T) {
	t.Log("Loading configuration from " + os.Getenv("BCDA_API_CONFIG_PATH"))
	cfg, err := LoadConfig()
	assert.NoError(t, err)
	assert.NotNil(t, cfg)
	assert.Len(t, cfg.ACOConfigs, 18)
	for _, acoCfg := range cfg.ACOConfigs {
		assert.NotNil(t, acoCfg.patternExp)
		if acoCfg.PerfYearTransition != "" {
			assert.False(t, acoCfg.perfYear.IsZero(), "perfYear should be set")
		}
		t.Log(toJSON(acoCfg))
	}
	// Ensure that fields with the same name can be represented by different values
	// NOTE: These values come from local.env
	assert.Equal(t, 0, cfg.CutoffDurationDays)
	assert.Equal(t, 180, cfg.RunoutConfig.CutoffDurationDays)
	assert.Equal(t, false, cfg.RateLimitConfig.All)
	assert.Equal(t, 1, len(cfg.RateLimitConfig.ACOs))
	assert.Equal(t, "A4875", cfg.RateLimitConfig.ACOs[0])
	t.Log(toJSON(cfg))
	t.Log(toJSON(cfg.RunoutConfig))
}

func TestIsSupportedACO(t *testing.T) {
	tests := []struct {
		name     string
		cmsID    string
		expected bool
		cfg      *Config
	}{
		{"ACO Cfg present but is disabled", "TEST1234", false, &Config{ACOConfigs: []ACOConfig{{patternExp: compileRegex(t, constants.RegexACOID), Disabled: true}}}},
		{"ACO Cfg present and is enabled", "TEST1234", true, &Config{ACOConfigs: []ACOConfig{{patternExp: compileRegex(t, constants.RegexACOID), Disabled: false}}}},
		{"ACO Cfg not present", "DNE1234", false, &Config{ACOConfigs: []ACOConfig{{patternExp: compileRegex(t, constants.RegexACOID), Disabled: false}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.cfg.IsSupportedACO(tt.cmsID))
		})
	}
}

func TestLookbackTime(t *testing.T) {
	r, err := rand.Int(rand.Reader, big.NewInt(4))
	if err != nil {
		t.Fatalf("Failed to generate random number: %v", err)
	}
	lookback := int(r.Int64()) + 1

	now := time.Now()
	perfYearPast, perfYearFuture := now.Add(-30*24*time.Hour), now.Add(30*24*time.Hour)

	tests := []struct {
		name        string
		ACOID       string
		cfg         *ACOConfig
		expPerfYear time.Time
	}{
		// We make the call before the performance year transition, we use the previous year as the reference time and then subtract
		// the lookback period. That's why we do the lookback+1
		{"BeforePerfYearTransition", "A1234", &ACOConfig{perfYear: perfYearFuture, LookbackYears: lookback}, expectedPerfYear(perfYearFuture, lookback+1)},
		// We make the call after the performance year transition, so we use the current year as the baseline, then subtract lookback.
		{"AfterPerfYearTransition", "A1234", &ACOConfig{perfYear: perfYearPast, LookbackYears: lookback}, expectedPerfYear(perfYearPast, lookback)},
		{"noPerfYear", "A1234", &ACOConfig{LookbackYears: lookback}, time.Time{}},
		{"noLookback", "A1234", &ACOConfig{perfYear: now}, time.Time{}},
		{"noPerfYearNoLookback", "A1234", &ACOConfig{}, time.Time{}},
		{"GUIDE EPT", "GUIDE-0001", &ACOConfig{}, GUIDEEPTLookbackDate},
		{"GUIDE NPT", "GUIDE-0000", &ACOConfig{}, GUIDENPTLookbackDate},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.True(t, tt.expPerfYear.Equal(tt.cfg.LookbackTime(tt.ACOID)),
				"Times should equal. Have %s. Expected %s.", tt.cfg.LookbackTime(tt.ACOID), tt.expPerfYear)
		})
	}
}

func expectedPerfYear(base time.Time, minusYears int) time.Time {
	return time.Date(base.Year()-minusYears, base.Month(), base.Day(), 0, 0, 0, 0, time.UTC)
}

func TestSupportedACOs(t *testing.T) {
	cfg, err := LoadConfig()
	require.NoError(t, err)

	tests := []struct {
		name        string
		cmsID       string
		isSupported bool
	}{
		{"SSP too short", "A999", false},
		{"SSP too long", "A99999", false},
		{"SSP invalid characters", "A999A", false},
		{"valid SSP", "A9999", true},

		{"NGACO too short", "V99", false},
		{"NGACO too long", "V9999", false},
		{"NGACO invalid characters", "V99V", false},
		{"valid NGACO", "V999", true},

		{"CEC too short", "E999", false},
		{"CEC too long", "E99999", false},
		{"CEC invalid characters", "E999E", false},
		{"valid CEC", "E9999", true},

		{"CKCC too short", "C999", false},
		{"CKCC too long", "C99999", false},
		{"CKCC invalid characters", "C999V", false},
		{"valid CKCC", "C9999", true},

		{"KCF too short", "K999", false},
		{"KCF too long", "K99999", false},
		{"KCF invalid characters", "K999V", false},
		{"valid KCF", "K9999", true},

		{"DC too short", "D999", false},
		{"DC too long", "D99999", false},
		{"DC invalid characters", "D999V", false},
		{"valid DC", "D9999", true},

		{"MDTCOC too short", "CT999", false},
		{"MDTCOC too long", "CT9999999", false},
		{"MDTCOC invalid characters", "CT999V", false},
		{"valid MDTCOC", "CT99999", true},

		{"CDAC too short", "DA999", false},
		{"CDAC too long", "DA9999999", false},
		{"CDAC invalid characters", "DA999V", false},
		{"valid CDAC", "DA9999", true},

		{"GUIDE too short", "GUIDE-999", false},
		{"GUIDE too long", "GUIDE-9999999", false},
		{"GUIDE invalid characters", "GUIDE99999", false},
		{"valid GUIDE", "GUIDE-9999", true},

		{"Iota too short", "IOTA12", false},
		{"Iota too long", "IOTA0123", false},
		{"Iota invalid characters 1", "IOTA12Z", false},
		{"Iota invalid characters 2", "IOTA1YZ", false},
		{"Iota invalid characters 3", "IOTAXYZ", false},
		{"valid Iota", "IOTA123", true},

		{"SBX too short", "SBXB1", false},
		{"SBX too long", "SBXPA0123", false},
		{"SBX invalid characters 1", "SBX0A123", false},
		{"SBX invalid characters 2", "SBXA0123", false},
		{"SBX invalid characters 3", "SBXADXYZ", false},
		{"valid SBX", "SBXAD123", true},

		{"Unregistered ACO", "Z1234", false},

		{"ACCESS too short", "ACCES999", false},
		{"ACCESS too long", "ACCES9999999", false},
		{"ACCESS invalid characters", "ACCES-99999", false},
		{"valid ACCESS", "ACCES99999", true},

		{"LEAD too short", "L999", false},
		{"LEAD too long", "L99999", false},
		{"LEAD invalid characters", "L999V", false},
		{"valid LEAD", "L9999", true},

		{"AHEAD too short", "HMD999", false},
		{"AHEAD too long", "HMDS99999", false},
		{"AHEAD invalid indicator", "HMDX9999", false},
		{"valid AHEAD State Entity", "HMDS0001", true},
		{"valid AHEAD Hospital", "HMDH1234", true},
		{"valid AHEAD PCA Practice", "HMDP5678", true},
		{"valid AHEAD Geo ACO", "HMDG9999", true},
		{"valid AHEAD Legacy MDPCP", "MD1234", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(sub *testing.T) {
			match := cfg.IsSupportedACO(tt.cmsID)
			assert.Equal(sub, tt.isSupported, match)
		})
	}
}

func TestIsTestACO(t *testing.T) {
	cfg := &Config{}

	tests := []struct {
		name        string
		cmsID       string
		isTestACO   bool
		priorityEnv string
		priorityIDs string
	}{
		{"Empty CMSID", "", false, "", ""},
		{"Standard TEST ACO TEST001", "TEST001", true, "", ""},
		{"Standard TEST ACO TEST994", "TEST994", true, "", ""},
		{"Test ACO A9996", "A9996", true, "", ""},
		{"Test ACO A9990", "A9990", true, "", ""},
		{"Test ACO A8880", "A8880", true, "", ""},
		{"Test ACO D9991", "D9991", true, "", ""},
		{"Test ACO E9994", "E9994", true, "", ""},
		{"Test ACO V994", "V994", true, "", ""},
		{"Test ACO T8882", "T8882", true, "", ""},
		{"Real ACO A1001", "A1001", false, "", ""},
		{"Real ACO C1234", "C1234", false, "", ""},
		{"Real ACO D0005", "D0005", false, "", ""},
		{"Real ACO GUIDE-0001", "GUIDE-0001", false, "", ""},
		{"Priority ACO regex match", "X9996", true, "^[A-Z]99([0-9]|9[0-9])$", ""},
		{"Priority ACO list match", "X9994", true, "", "A9990,A9991,A9992,A9993,A9994,X9994,V994"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(sub *testing.T) {
			conf.SetEnv(sub, "PRIORITY_ACO_REG_EX", tt.priorityEnv)
			conf.SetEnv(sub, "PRIORITY_ACO_IDS", tt.priorityIDs)
			assert.Equal(sub, tt.isTestACO, cfg.IsTestACO(tt.cmsID))
		})
	}
}

func TestIsSharedExportModel(t *testing.T) {
	cfg, err := LoadConfig()
	require.NoError(t, err)

	tests := []struct {
		name      string
		cmsID     string
		isSEModel bool
	}{
		{"Empty CMSID", "", false},
		{"Non shared backend ACO", "TEST001", false},
		{"Shared Backend - DPC", "DPC-1", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(sub *testing.T) {
			y := cfg.IsSharedExportModel(tt.cmsID)
			assert.Equal(sub, tt.isSEModel, y)
		})
	}
}

func TestIsACOV1V2DeniedAccess(t *testing.T) {
	cfg, err := LoadConfig()
	require.NoError(t, err)

	tests := []struct {
		name     string
		cmsID    string
		isDenied bool
	}{
		{"Allowed SSP", "A9994", false},
		{"Denied ACCESS", "ACCES00001", true},
		{"Denied GUIDE", "GUIDE-00001", true},
		{"Denied LEAD", "L1234", true},
		{"Denied AHEAD State Entity", "HMDS0001", true},
		{"Denied AHEAD Hospital", "HMDH1234", true},
		{"Denied AHEAD PCA Practice", "HMDP5678", true},
		{"Denied AHEAD Geo ACO", "HMDG9999", true},
		{"Denied AHEAD Legacy MDPCP", "MD1234", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(sub *testing.T) {
			denied := cfg.IsACOV1V2DeniedAccess(tt.cmsID)
			assert.Equal(sub, tt.isDenied, denied)
		})
	}
}

func compileRegex(t *testing.T, pattern string) *regexp.Regexp {
	patternExp, err := regexp.Compile(pattern)
	assert.NoError(t, err)
	return patternExp
}
