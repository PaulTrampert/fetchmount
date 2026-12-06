package main

import "testing"

func TestIdentify(t *testing.T) {
	for text, want := range map[string]string{
		"MIT License\n\nPermission is hereby granted, free of charge, to any person":                                      "MIT",
		"                                 Apache License\n                           Version 2.0, January 2004":           "Apache-2.0",
		"Redistribution and use in source and binary forms, with or without\nmodification ... Neither the name of Google": "BSD-3-Clause",
		"Redistribution and use in source and binary forms, with or without modification, are permitted":                  "BSD-2-Clause",
		"Mozilla Public License Version 2.0":                                               "MPL-2.0",
		"GNU LESSER GENERAL PUBLIC LICENSE\n Version 3, 29 June 2007":                      "LGPL-3.0",
		"Permission to use, copy, modify, and/or distribute this software for any purpose": "ISC",
		"Copyright 2015 Some Company. This product includes software developed at":         "",
	} {
		if got := identify(text); got != want {
			t.Errorf("identify(%.40q) = %q, want %q", text, got, want)
		}
	}
}

func TestLicenseFile(t *testing.T) {
	for name, want := range map[string]bool{"LICENSE": true, "LICENSE.txt": true, "license-mit": true, "COPYING": true,
		"NOTICE.md": true, "LICENSE_go": true, "licensemanager.go": false, "README.md": false} {
		if licenseFile.MatchString(name) != want {
			t.Errorf("%s: %v, want %v", name, !want, want)
		}
	}
}
