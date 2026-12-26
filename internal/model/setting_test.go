package model

import "testing"

func TestSettingLogMaxFinishedValidate(t *testing.T) {
	cases := []struct {
		value string
		ok    bool
	}{
		{"9", false},
		{"10", true},
		{"50", true},
		{"200", true},
		{"201", false},
		{"abc", false},
		{"", false},
	}
	for _, tc := range cases {
		setting := Setting{Key: SettingKeyLogMaxFinished, Value: tc.value}
		err := setting.Validate()
		if tc.ok && err != nil {
			t.Fatalf("value %q: unexpected error: %v", tc.value, err)
		}
		if !tc.ok && err == nil {
			t.Fatalf("value %q: expected error", tc.value)
		}
	}
}
