package catalog

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestSummarize(t *testing.T) {
	s := Summarize(json.RawMessage(`{
		"name": "acme_camera", "description": "Scans documents.",
		"homepage": "https://acme.example.com", "repository": "https://github.com/acme/camera",
		"issue_tracker": "https://github.com/acme/camera/issues", "documentation": "https://docs.acme.example.com",
		"funding": ["https://acme.example.com/fund", 7], "topics": ["Camera", "scanner", ""],
		"environment": {"sdk": ">=3.5.0 <4.0.0", "flutter": ">=3.22.0"},
		"dependencies": {
			"meta": "^1.11.0", "flutter": {"sdk": "flutter"}, "fork": {"git": {"url": "https://example.com/x.git"}},
			"local": {"path": "../local"}, "hosted": {"hosted": "https://pub.example.com", "version": "^2.0.0"}, "loose": null
		},
		"flutter": {"plugin": {"platforms": {"ios": {}, "android": {}, "fuchsia": {}}}}
	}`))
	want := Summary{
		Name: "acme_camera", Description: "Scans documents.",
		Homepage: "https://acme.example.com", Repository: "https://github.com/acme/camera",
		IssueTracker: "https://github.com/acme/camera/issues", Documentation: "https://docs.acme.example.com",
		Funding: []string{"https://acme.example.com/fund"}, Topics: []string{"camera", "scanner"},
		Dependencies: []Dependency{
			{Name: "flutter", Constraint: "sdk: flutter", SDK: "flutter"}, {Name: "fork", Constraint: "git"},
			{Name: "hosted", Constraint: "^2.0.0"}, {Name: "local", Constraint: "path"},
			{Name: "loose", Constraint: "any"}, {Name: "meta", Constraint: "^1.11.0"},
		},
		DartSDK: ">=3.5.0 <4.0.0", Flutter: true, Plugin: true, PluginPlatforms: []string{"android", "ios"},
	}
	if !reflect.DeepEqual(s, want) {
		t.Errorf("Summarize:\n got %+v\nwant %+v", s, want)
	}

	// Whatever was stored, a summary comes back and nothing panics.
	for _, doc := range []string{``, `null`, `[]`, `"text"`, `{"dependencies": 3, "environment": [], "flutter": "x", "topics": {}, "platforms": 1}`, `{"flutter": {"plugin": null}}`} {
		Summarize(json.RawMessage(doc))
	}
	if s := Summarize(json.RawMessage(`{"platforms": {"web": null, "linux": null, "toaster": null}}`)); !reflect.DeepEqual(s.DeclaredPlatforms, []string{"linux", "web"}) {
		t.Errorf("declared platforms = %v", s.DeclaredPlatforms)
	}
	if s := Summarize(json.RawMessage(`{"dependencies": {"flutter": {"sdk": "flutter"}}}`)); !s.Flutter || s.Plugin {
		t.Errorf("a dependency on the Flutter SDK: Flutter = %v, Plugin = %v", s.Flutter, s.Plugin)
	}
}

func TestMinSDK(t *testing.T) {
	for constraint, want := range map[string]string{
		"^3.5.0": "3.5", ">=2.12.0 <4.0.0": "2.12", " >=3.0.0-417.beta <4.0.0": "3.0", "3.4.1": "3.4",
		"": "", "any": "", "<4.0.0": "", "nonsense": "",
	} {
		if got := MinSDK(constraint); got != want {
			t.Errorf("MinSDK(%q) = %q, want %q", constraint, got, want)
		}
	}
}

func TestPlatformsOf(t *testing.T) {
	all := Platforms
	native := []string{"android", "ios", "linux", "macos", "windows"}
	cases := []struct {
		name     string
		summary  Summary
		imports  []string
		analyzed bool
		want     []string
	}{
		{"what the pubspec declares wins", Summary{DeclaredPlatforms: []string{"web"}, Plugin: true, PluginPlatforms: []string{"ios"}}, []string{"io"}, true, []string{"web"}},
		{"a plugin supports what it implements", Summary{Plugin: true, PluginPlatforms: []string{"android", "ios"}}, nil, true, []string{"android", "ios"}},
		{"a plugin that names no platform", Summary{Plugin: true}, nil, true, nil},
		{"unknown without analysis", Summary{}, nil, false, nil},
		{"plain Dart runs everywhere", Summary{}, []string{"async", "convert"}, true, all},
		{"dart:io is not for the web", Summary{}, []string{"io"}, true, native},
		{"dart:js_interop is only for the web", Summary{}, []string{"js_interop"}, true, []string{"web"}},
		{"both kinds: conditional imports", Summary{}, []string{"io", "html"}, true, all},
		{"a Flutter package runs wherever Flutter does", Summary{Flutter: true}, nil, true, all},
	}
	for _, c := range cases {
		if got := PlatformsOf(c.summary, c.imports, c.analyzed); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if got := SDKsOf(Summary{}); !reflect.DeepEqual(got, []string{"dart", "flutter"}) {
		t.Errorf("SDKs of a Dart package: %v", got)
	}
	if got := SDKsOf(Summary{Flutter: true}); !reflect.DeepEqual(got, []string{"flutter"}) {
		t.Errorf("SDKs of a Flutter package: %v", got)
	}
}

func TestTags(t *testing.T) {
	s := Summary{
		Flutter: true, Plugin: true, Topics: []string{"camera", "two words", "camera"},
		Dependencies: []Dependency{{Name: "meta"}, {Name: "flutter"}},
	}
	got := Tags(s, []string{"android", "ios"}, "MIT", []string{"Ada@Example.com", "bob@example.com"})
	want := []string{
		"dependency:flutter", "dependency:meta", "is:plugin", "license:mit", "platform:android", "platform:ios",
		"sdk:flutter", "topic:camera", "topic:two-words", "uploader:ada@example.com", "uploader:bob@example.com",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Tags:\n got %v\nwant %v", got, want)
	}
	if got := Tags(Summary{}, nil, "", nil); !reflect.DeepEqual(got, []string{"sdk:dart", "sdk:flutter"}) {
		t.Errorf("tags of an empty package: %v", got)
	}
}

func TestQueries(t *testing.T) {
	cases := []struct {
		q, text string
		tags    []string
	}{
		{"", "", nil},
		{"  http   client ", "http client", nil},
		{"sdk:flutter http", "http", []string{"sdk:flutter"}},
		{"http SDK:Flutter platform:web sdk:flutter", "http", []string{"sdk:flutter", "platform:web"}},
		{"is:plugin", "", []string{"is:plugin"}},
		// Not tags: an unknown kind, an empty value, and an address.
		{"foo:bar sdk: http://x", "foo:bar sdk: http://x", nil},
	}
	for _, c := range cases {
		text, tags := ParseQuery(c.q)
		if text != c.text || !reflect.DeepEqual(tags, c.tags) {
			t.Errorf("ParseQuery(%q) = %q, %v; want %q, %v", c.q, text, tags, c.text, c.tags)
		}
	}
	if got := FormatQuery("http", []string{"sdk:dart", "is:plugin"}); got != "sdk:dart is:plugin http" {
		t.Errorf("FormatQuery = %q", got)
	}
	steps := []struct{ q, tag, want string }{
		{"http", "sdk:flutter", "sdk:flutter http"},
		{"sdk:flutter http", "platform:web", "sdk:flutter platform:web http"},
		{"sdk:flutter platform:web http", "sdk:flutter", "platform:web http"},
		{"platform:web", "platform:web", ""},
	}
	for _, s := range steps {
		if got := ToggleTag(s.q, s.tag); got != s.want {
			t.Errorf("ToggleTag(%q, %q) = %q, want %q", s.q, s.tag, got, s.want)
		}
	}
}

func TestLicenseName(t *testing.T) {
	cases := map[string]string{
		"":     "",
		" \n ": "",
		"Apache License\n                           Version 2.0, January 2004":                                 "Apache-2.0",
		"MIT License\n\nPermission is hereby granted, free of charge, to any person\nobtaining a copy of this": "MIT",
		"Redistribution and use in source and binary forms, with or without modification...":                   "BSD-2-Clause",
		"Redistribution and use in source and binary forms...\n* Neither the name of Acme nor":                 "BSD-3-Clause",
		"GNU GENERAL PUBLIC LICENSE\nVersion 3, 29 June 2007":                                                  "GPL-3.0",
		"GNU GENERAL PUBLIC LICENSE\nVersion 2, June 1991":                                                     "GPL-2.0",
		"GNU LESSER GENERAL PUBLIC LICENSE\nVersion 3, 29 June 2007":                                           "LGPL-3.0",
		"GNU AFFERO GENERAL PUBLIC LICENSE\nVersion 3":                                                         "AGPL-3.0",
		"Mozilla Public License Version 2.0":                                                                   "MPL-2.0",
		"Permission to use, copy, modify, and/or distribute this software for any purpose":                     "ISC",
		"This is free and unencumbered software released into the public domain.":                              "Unlicense",
		"Creative Commons Legal Code\n\nCC0 1.0 Universal":                                                     "CC0-1.0",
		"Proprietary. All rights reserved by Acme Corp.":                                                       "custom",
		strings.Repeat("words ", 5000):                                                                         "custom",
	}
	for text, want := range cases {
		if got := LicenseName(text); got != want {
			t.Errorf("LicenseName(%.40q) = %q, want %q", text, got, want)
		}
	}
}
