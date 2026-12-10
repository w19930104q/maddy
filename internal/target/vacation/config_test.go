/*
Maddy Mail Server - Composable all-in-one email server.
Copyright © 2019-2026 Max Mazurov <foxcpp@disroot.org>, Maddy Mail Server contributors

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

package vacation

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/foxcpp/maddy/framework/config"
	"github.com/foxcpp/maddy/framework/container"
	"github.com/foxcpp/maddy/framework/module/modules"
	_ "github.com/foxcpp/maddy/internal/target/smtp"
	"github.com/foxcpp/maddy/internal/testutils"
)

func TestConfigureWiresWrappedAndReplyTargets(t *testing.T) {
	c := container.New()
	container.Global = c

	inner := &testutils.Target{InstName: "inner"}
	require.NoError(t, c.Modules.Register(inner, func() error { return nil }))

	node := config.Node{
		Name: "target.vacation",
		Args: []string{"vacation"},
		Children: []config.Node{
			{Name: "db", Args: []string{filepath.Join(t.TempDir(), "vacation.db")}},
			{Name: "hostname", Args: []string{"maddy.test"}},
			{Name: "workers", Args: []string{"1"}},
			{Name: "deliver_to", Args: []string{"&inner"}},
			{Name: "reply_target", Args: []string{"target.smtp", "tcp://127.0.0.1:1"}},
		},
	}
	globals := map[string]interface{}{"hostname": "maddy.test"}

	factory := modules.Get(modName)
	require.NotNil(t, factory)
	mod, err := factory(c, modName, "cfgtest")
	require.NoError(t, err)

	vm := mod.(*Module)
	require.NoError(t, vm.Configure(nil, config.NewMap(globals, node)))
	require.NotNil(t, vm.store)
	require.NotNil(t, vm.next)
	require.NotNil(t, vm.replyTarget)
	require.Equal(t, 1, vm.workerCount)
	require.Equal(t, "maddy.test", vm.hostname)

	require.NoError(t, vm.Stop())
}
