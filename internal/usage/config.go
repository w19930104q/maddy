/*
Maddy Mail Server - Composable all-in-one email server.
Copyright © 2019-2026 Max Mazurov <fox.cpp@disroot.org>, Maddy Mail Server contributors

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU General Public License as published by
the Free Software Foundation, either version 3 of the License, or
(at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
GNU General Public License for more details.

You should have received a copy of the GNU General Public License
along with this program.  If not, see <https://www.gnu.org/licenses/>.
*/

package usage

import (
	"errors"
	"strconv"
	"strings"

	"github.com/foxcpp/maddy/framework/config"
)

var errMissingQuotaSize = errors.New("missing quota size")

// ParseQuotaDirective parses one repeated "quota" configuration directive.
//
// Supported forms are:
//
//	quota 10G
//	quota default 10G
//	quota domain example.org 100G
//	quota account alice@example.org 5G
func ParseQuotaDirective(node config.Node, policy *Policy) error {
	if len(node.Args) == 0 {
		return config.NodeErr(node, "expected quota value or scope")
	}

	switch strings.ToLower(node.Args[0]) {
	case "default":
		limit, err := ParseSizeArgs(node.Args[1:])
		if err != nil {
			return config.NodeErr(node, "invalid default quota: %v", err)
		}
		policy.SetDefault(limit)
		return nil
	case "domain":
		if len(node.Args) < 3 {
			return config.NodeErr(node, "expected quota domain <domain> <size>")
		}
		limit, err := ParseSizeArgs(node.Args[2:])
		if err != nil {
			return config.NodeErr(node, "invalid domain quota: %v", err)
		}
		if err := policy.AddDomain(node.Args[1], limit); err != nil {
			return config.NodeErr(node, "%v", err)
		}
		return nil
	case "account", "user":
		if len(node.Args) < 3 {
			return config.NodeErr(node, "expected quota account <account> <size>")
		}
		limit, err := ParseSizeArgs(node.Args[2:])
		if err != nil {
			return config.NodeErr(node, "invalid account quota: %v", err)
		}
		if err := policy.AddAccount(node.Args[1], limit); err != nil {
			return config.NodeErr(node, "%v", err)
		}
		return nil
	default:
		limit, err := ParseSizeArgs(node.Args)
		if err != nil {
			return config.NodeErr(node, "invalid quota: %v", err)
		}
		policy.SetDefault(limit)
		return nil
	}
}

// ParseSizeArgs accepts the same size syntax as config.Map.DataSize, including
// split values such as "10G 5M".
func ParseSizeArgs(args []string) (int64, error) {
	if len(args) == 0 {
		return 0, errMissingQuotaSize
	}
	joined := strings.Join(args, " ")
	if bare, err := strconv.ParseInt(strings.TrimSpace(joined), 10, 64); err == nil {
		if bare < 0 {
			return 0, errors.New("quota size must not be negative")
		}
		return bare, nil
	}
	value, err := config.ParseDataSize(joined)
	if err != nil {
		return 0, err
	}
	return int64(value), nil
}
