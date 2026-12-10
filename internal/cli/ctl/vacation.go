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

package ctl

import (
	"fmt"
	"os"
	"text/tabwriter"

	maddycli "github.com/foxcpp/maddy/internal/cli"
	"github.com/foxcpp/maddy/internal/cli/clitools"
	"github.com/foxcpp/maddy/internal/target/vacation"
	"github.com/urfave/cli/v2"
)

func vacationStoreFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:  "db",
			Usage: "Open the vacation SQLite database directly instead of a configured `cfg-block`",
		},
		&cli.StringFlag{
			Name:    "cfg-block",
			Aliases: []string{"block"},
			Usage:   "Name of the target.vacation configuration block to use",
			Value:   "vacation",
			EnvVars: []string{"MADDY_VACATION_BLOCK"},
		},
	}
}

func openVacationStore(ctx *cli.Context) (*vacation.Store, func(), error) {
	if dbPath := ctx.String("db"); dbPath != "" {
		store, err := vacation.OpenStore(dbPath)
		if err != nil {
			return nil, nil, err
		}
		return store, func() { _ = store.Close() }, nil
	}

	_, mod, err := getCfgBlockModule(ctx)
	if err != nil {
		return nil, nil, err
	}
	vacationMod, ok := mod.(*vacation.Module)
	if !ok {
		return nil, nil, cli.Exit(fmt.Sprintf("configuration block %s is not a target.vacation module", ctx.String("cfg-block")), 2)
	}
	return vacationMod.Store(), func() { closeIfNeeded(mod) }, nil
}

func init() {
	maddycli.AddSubcommand(&cli.Command{
		Name:  "vacation",
		Usage: "Manage per-user vacation auto-reply settings",
		Description: `Manage start/end times and message text for target.vacation.

The server reads changes immediately. Each recipient/sender pair receives at
most one reply per configured deduplication window (default 24 hours).

The usual deployment is to define a top-level target.vacation block and pass
its name with --cfg-block. For scripting or testing, --db can point directly
at the SQLite database used by the module.
`,
		Subcommands: []*cli.Command{
			{
				Name:      "set",
				Usage:     "Create or replace vacation settings for one address",
				ArgsUsage: "EMAIL",
				Flags: append(vacationStoreFlags(),
					&cli.StringFlag{
						Name:     "start",
						Usage:    "Start time in RFC3339 or '2006-01-02 15:04:05' form",
						Required: true,
					},
					&cli.StringFlag{
						Name:     "end",
						Usage:    "End time in RFC3339 or '2006-01-02 15:04:05' form",
						Required: true,
					},
					&cli.StringFlag{
						Name:  "subject",
						Usage: "Reply subject without the automatic 'Auto: ' prefix",
						Value: "Out of office",
					},
					&cli.StringFlag{
						Name:  "body",
						Usage: "Plain-text reply body",
					},
					&cli.StringFlag{
						Name:  "body-file",
						Usage: "Read the plain-text reply body from this file",
					},
					&cli.StringFlag{
						Name:  "from-name",
						Usage: "Display name used in the reply From header",
					},
					&cli.StringFlag{
						Name:  "from-address",
						Usage: "Address used in the reply From and envelope sender (defaults to EMAIL)",
					},
					&cli.StringFlag{
						Name:  "reply-to",
						Usage: "Optional Reply-To address for the vacation reply",
					},
				),
				Action: vacationSet,
			},
			{
				Name:      "get",
				Usage:     "Show vacation settings for one address",
				ArgsUsage: "EMAIL",
				Flags:     vacationStoreFlags(),
				Action:    vacationGet,
			},
			{
				Name:   "list",
				Usage:  "List all vacation settings",
				Flags:  vacationStoreFlags(),
				Action: vacationList,
			},
			{
				Name:      "remove",
				Usage:     "Remove vacation settings for one address",
				ArgsUsage: "EMAIL",
				Flags: append(vacationStoreFlags(),
					&cli.BoolFlag{
						Name:    "yes",
						Aliases: []string{"y"},
						Usage:   "Do not ask for confirmation",
					},
				),
				Action: vacationRemove,
			},
		},
	})
}

func vacationSet(ctx *cli.Context) error {
	user := ctx.Args().First()
	if user == "" {
		return cli.Exit("Error: EMAIL is required", 2)
	}

	start, err := vacation.ParseTime(ctx.String("start"))
	if err != nil {
		return cli.Exit(err.Error(), 2)
	}
	end, err := vacation.ParseTime(ctx.String("end"))
	if err != nil {
		return cli.Exit(err.Error(), 2)
	}

	body := ctx.String("body")
	if bodyFile := ctx.String("body-file"); bodyFile != "" {
		if body != "" {
			return cli.Exit("Error: --body and --body-file are mutually exclusive", 2)
		}
		data, err := os.ReadFile(bodyFile)
		if err != nil {
			return cli.Exit(fmt.Sprintf("Error: read body file: %v", err), 2)
		}
		body = string(data)
	}
	if body == "" {
		return cli.Exit("Error: --body or --body-file is required", 2)
	}

	settings := vacation.Settings{
		Owner:       user,
		Start:       start,
		End:         end,
		Subject:     ctx.String("subject"),
		Body:        body,
		FromName:    ctx.String("from-name"),
		FromAddress: ctx.String("from-address"),
		ReplyTo:     ctx.String("reply-to"),
	}
	if err := settings.Validate(); err != nil {
		return cli.Exit(err.Error(), 2)
	}

	store, cleanup, err := openVacationStore(ctx)
	if err != nil {
		return err
	}
	defer cleanup()

	if err := store.SetSettings(ctx.Context, settings); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(os.Stdout, "Vacation settings saved for %s.\n", settings.Owner)
	return nil
}

func vacationGet(ctx *cli.Context) error {
	user := ctx.Args().First()
	if user == "" {
		return cli.Exit("Error: EMAIL is required", 2)
	}
	store, cleanup, err := openVacationStore(ctx)
	if err != nil {
		return err
	}
	defer cleanup()

	settings, ok, err := store.GetSettings(ctx.Context, user)
	if err != nil {
		return err
	}
	if !ok {
		return cli.Exit(fmt.Sprintf("No vacation settings for %s", user), 1)
	}
	printSettings(settings)
	return nil
}

func vacationList(ctx *cli.Context) error {
	store, cleanup, err := openVacationStore(ctx)
	if err != nil {
		return err
	}
	defer cleanup()

	settingsList, err := store.ListSettings(ctx.Context)
	if err != nil {
		return err
	}
	if len(settingsList) == 0 {
		fmt.Fprintln(os.Stderr, "No vacation settings configured.")
		return nil
	}

	writer := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(writer, "ADDRESS\tSTART (UTC)\tEND (UTC)\tSUBJECT")
	for _, settings := range settingsList {
		_, _ = fmt.Fprintf(writer, "%s\t%s\t%s\t%s\n",
			settings.Owner, vacation.FormatTime(settings.Start),
			vacation.FormatTime(settings.End), settings.Subject)
	}
	return writer.Flush()
}

func vacationRemove(ctx *cli.Context) error {
	user := ctx.Args().First()
	if user == "" {
		return cli.Exit("Error: EMAIL is required", 2)
	}
	if !ctx.Bool("yes") && !clitools.Confirmation(fmt.Sprintf("Remove vacation settings for %s?", user), false) {
		fmt.Fprintln(os.Stderr, "Aborted.")
		return nil
	}

	store, cleanup, err := openVacationStore(ctx)
	if err != nil {
		return err
	}
	defer cleanup()

	removed, err := store.DeleteSettings(ctx.Context, user)
	if err != nil {
		return err
	}
	if !removed {
		return cli.Exit(fmt.Sprintf("No vacation settings for %s", user), 1)
	}
	_, _ = fmt.Fprintf(os.Stdout, "Vacation settings removed for %s.\n", user)
	return nil
}

func printSettings(settings vacation.Settings) {
	fmt.Printf("Address:      %s\n", settings.Owner)
	fmt.Printf("Start (UTC):  %s\n", vacation.FormatTime(settings.Start))
	fmt.Printf("End (UTC):    %s\n", vacation.FormatTime(settings.End))
	fmt.Printf("Subject:      %s\n", settings.Subject)
	if settings.FromName != "" || settings.FromAddress != "" {
		fmt.Printf("From:         %s <%s>\n", settings.FromName, settings.FromAddress)
	}
	if settings.ReplyTo != "" {
		fmt.Printf("Reply-To:     %s\n", settings.ReplyTo)
	}
	fmt.Printf("Body:\n%s\n", settings.Body)
}
