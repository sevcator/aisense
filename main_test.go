package main

import (
	"reflect"
	"testing"
)

func TestNormalizeDebugLastArgs(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{name: "bare flag defaults to auto", in: []string{"aisense", "--debug-last"}, want: []string{"aisense", "--debug-last=auto"}},
		{name: "bare flag before another flag", in: []string{"aisense", "--debug-last", "--debug-errors"}, want: []string{"aisense", "--debug-last=auto", "--debug-errors"}},
		{name: "separate mode", in: []string{"aisense", "--debug-last", "all"}, want: []string{"aisense", "--debug-last", "all"}},
		{name: "equals mode", in: []string{"aisense", "--debug-last=auto", "--debug-errors"}, want: []string{"aisense", "--debug-last=auto", "--debug-errors"}},
		{name: "empty equals mode", in: []string{"aisense", "--debug-last="}, want: []string{"aisense", "--debug-last=auto"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeDebugLastArgs(append([]string(nil), tc.in...)); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("normalizeDebugLastArgs(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestDebugLastModeFlag(t *testing.T) {
	cases := []struct {
		value string
		set   bool
		want  string
	}{
		{value: "", set: false, want: ""},
		{value: "", set: true, want: "auto"},
		{value: "ALL", set: true, want: "all"},
		{value: "auto", set: true, want: "auto"},
		{value: "true", set: true, want: "auto"},
	}
	for _, tc := range cases {
		if got := debugLastModeFlag(tc.value, tc.set); got != tc.want {
			t.Fatalf("debugLastModeFlag(%q, %v) = %q, want %q", tc.value, tc.set, got, tc.want)
		}
	}
}
