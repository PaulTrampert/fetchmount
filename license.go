// Package fetchmount holds fetchmount's license, so that the binaries can
// show it (About window, fetchmount about). It is here because go:embed
// reaches only files at or below the package's directory.
package fetchmount

import _ "embed"

// License is the text of LICENSE.
//
//go:embed LICENSE
var License string
