package catalog

import "strings"

// LicenseName names the license whose text is given, by the wording that
// the common licenses are known by: "MIT", "BSD-3-Clause" and so on. Text
// that is not recognised is "custom", and no text is "".
//
// This looks for telltale phrases; it does not compare the whole text, so a
// license that was edited is still named after the one it started as.
func LicenseName(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	// Compare without regard to case, line breaks and spacing.
	t := strings.Join(strings.Fields(strings.ToLower(text)), " ")
	has := func(phrases ...string) bool {
		for _, p := range phrases {
			if !strings.Contains(t, p) {
				return false
			}
		}
		return true
	}
	switch {
	case has("apache license", "version 2.0"):
		return "Apache-2.0"
	case has("gnu affero general public license"):
		return "AGPL-3.0"
	case has("gnu lesser general public license", "version 3"):
		return "LGPL-3.0"
	case has("gnu lesser general public license", "version 2.1"):
		return "LGPL-2.1"
	case has("gnu general public license", "version 3"):
		return "GPL-3.0"
	case has("gnu general public license", "version 2"):
		return "GPL-2.0"
	case has("mozilla public license", "2.0"):
		return "MPL-2.0"
	case has("redistribution and use in source and binary forms"):
		if has("neither the name") {
			return "BSD-3-Clause"
		}
		return "BSD-2-Clause"
	case has("permission is hereby granted, free of charge, to any person obtaining a copy"):
		return "MIT"
	case has("permission to use, copy, modify, and/or distribute this software"),
		has("permission to use, copy, modify, and distribute this software"):
		return "ISC"
	case has("this is free and unencumbered software released into the public domain"):
		return "Unlicense"
	case has("creative commons", "cc0"):
		return "CC0-1.0"
	}
	return "custom"
}
