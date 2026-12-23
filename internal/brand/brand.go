// Package brand holds the tool's name, so that renaming it is a change in one place
// (plus the folder cmd/deployer, which names the binary).
package brand

import "strings"

const (
	// Name is the command, the systemd unit prefix and the system user.
	Name = "deployer"

	ConfigDir  = "/etc/" + Name
	ConfigFile = ConfigDir + "/" + Name + ".toml"
	StateDir   = "/var/lib/" + Name
)

// EnvPrefix starts every variable that the tool passes to a project's commands.
var EnvPrefix = strings.ToUpper(Name) + "_"
