/*
Maddy Mail Server - Composable all-in-one email server.
Copyright © 2026 Maddy Mail Server contributors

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

package directory

import (
	"path/filepath"

	"github.com/foxcpp/maddy/framework/config"
	"github.com/foxcpp/maddy/framework/container"
	"github.com/foxcpp/maddy/framework/module"
	"github.com/foxcpp/maddy/framework/module/modules"
)

func NewModule(c *container.C, modName, instName string) (module.Module, error) {
	return &Directory{
		modName:  modName,
		instName: instName,
		stateDir: c.Config.StateDirectory,
		logger:   c.DefaultLogger.Sublogger(modName),
	}, nil
}

// Configure reads the storage path and loads the directory. The same module
// instance is referenced by adminapi and by msgpipeline tables.
func (d *Directory) Configure(_ []string, cfg *config.Map) error {
	var dataPath string
	cfg.String("data_path", false, false, "", &dataPath)
	cfg.Bool("debug", true, false, &d.logger.Debug)
	if _, err := cfg.Process(); err != nil {
		return err
	}

	if dataPath == "" {
		dataPath = filepath.Join(d.stateDir, "directory.json")
	}
	if !filepath.IsAbs(dataPath) {
		dataPath = filepath.Join(d.stateDir, dataPath)
	}
	d.path = dataPath
	return d.load()
}

func init() {
	modules.Register(ModName, NewModule)
}
