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

package ctl

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	maddycli "github.com/foxcpp/maddy/internal/cli"
	"github.com/foxcpp/maddy/internal/deliverylog"
	"github.com/urfave/cli/v2"
)

type deliveryLogQueryBackend interface {
	Query(context.Context, deliverylog.Query) ([]deliverylog.Message, int, error)
}

func init() {
	maddycli.AddSubcommand(&cli.Command{
		Name:  "delivery-log",
		Usage: "Search persistent delivery outcome records",
		Subcommands: []*cli.Command{
			{
				Name:  "query",
				Usage: "Query delivery results by sender, recipient, time and status",
				Description: `Query the privacy-safe delivery log.

Examples:
  maddy delivery-log query --db /var/lib/maddy/delivery-log.db --to user@example.com
  maddy --config /etc/maddy/maddy.conf delivery-log query --cfg-block delivery_log \
      --from sender@example.com --since 2026-12-01T00:00:00Z --status rejected
  maddy delivery-log query --db delivery-log.db --format json --category recipient_unknown`,
				Flags: []cli.Flag{
					&cli.StringFlag{
						Name:  "db",
						Usage: "Path to delivery-log SQLite database (skips config loading)",
					},
					&cli.StringFlag{
						Name:    "cfg-block",
						Usage:   "delivery_log configuration block to open",
						Value:   deliverylog.ModuleName,
						EnvVars: []string{"MADDY_DELIVERY_LOG_BLOCK"},
					},
					&cli.StringFlag{
						Name:    "from",
						Aliases: []string{"sender"},
						Usage:   "Filter by exact envelope sender address",
					},
					&cli.StringFlag{
						Name:    "to",
						Aliases: []string{"recipient"},
						Usage:   "Filter by exact envelope recipient address",
					},
					&cli.StringFlag{
						Name:  "since",
						Usage: "Include records at or after this time (RFC3339 or YYYY-MM-DD)",
					},
					&cli.StringFlag{
						Name:  "until",
						Usage: "Include records at or before this time (RFC3339 or YYYY-MM-DD)",
					},
					&cli.StringFlag{
						Name: "status",
						Usage: "Filter by status: success, temporary_failure, permanent_failure, " +
							"rejected, partial_failure, aborted, failure",
					},
					&cli.StringFlag{
						Name:  "category",
						Usage: "Filter by stable reason category (for example recipient_unknown)",
					},
					&cli.StringFlag{
						Name:  "msg-id",
						Usage: "Filter by Maddy message ID",
					},
					&cli.IntFlag{
						Name:  "limit",
						Usage: "Maximum number of messages to print",
						Value: 100,
					},
					&cli.IntFlag{
						Name:  "offset",
						Usage: "Skip this many matching messages (newest-first ordering)",
						Value: 0,
					},
					&cli.StringFlag{
						Name:    "format",
						Aliases: []string{"f"},
						Usage:   "Output format: table, json or jsonl",
						Value:   "table",
					},
				},
				Action: deliveryLogQueryAction,
			},
		},
	})
}

func deliveryLogQueryAction(c *cli.Context) error {
	q, err := deliveryLogQueryFromFlags(c)
	if err != nil {
		return cli.Exit(err.Error(), 2)
	}

	var backend deliveryLogQueryBackend
	var reader *deliverylog.Reader
	if dbPath := c.String("db"); dbPath != "" {
		reader, err = deliverylog.OpenReader(dbPath)
		if err != nil {
			return cli.Exit(err.Error(), 1)
		}
		defer func() { _ = reader.Close() }()
		backend = reader
	} else {
		_, module, err := getCfgBlockModule(c)
		if err != nil {
			return err
		}
		defer closeIfNeeded(module)
		logModule, ok := module.(*deliverylog.Module)
		if !ok {
			return cli.Exit(fmt.Sprintf("configuration block %s is not a %s module",
				c.String("cfg-block"), deliverylog.ModuleName), 2)
		}
		backend = logModule
	}

	messages, total, err := backend.Query(c.Context, q)
	if err != nil {
		return cli.Exit(err.Error(), 1)
	}

	switch strings.ToLower(c.String("format")) {
	case "table":
		if err := printDeliveryLogTable(os.Stdout, messages, total, q); err != nil {
			return cli.Exit(err.Error(), 1)
		}
	case "json":
		return printDeliveryLogJSON(os.Stdout, messages, total, q, true)
	case "jsonl":
		return printDeliveryLogJSON(os.Stdout, messages, total, q, false)
	default:
		return cli.Exit("unsupported format: use table, json or jsonl", 2)
	}
	return nil
}

func deliveryLogQueryFromFlags(c *cli.Context) (deliverylog.Query, error) {
	q := deliverylog.Query{
		Sender:    c.String("from"),
		Recipient: c.String("to"),
		Category:  deliverylog.Category(c.String("category")),
		MessageID: c.String("msg-id"),
		Limit:     c.Int("limit"),
		Offset:    c.Int("offset"),
	}
	if status := c.String("status"); status != "" {
		q.Status = deliverylog.Status(status)
		if !q.Status.Valid() {
			return q, fmt.Errorf("invalid status %q", status)
		}
	}
	var err error
	if since := c.String("since"); since != "" {
		q.Since, err = parseDeliveryLogTime(since)
		if err != nil {
			return q, fmt.Errorf("invalid --since: %w", err)
		}
	}
	if until := c.String("until"); until != "" {
		q.Until, err = parseDeliveryLogTime(until)
		if err != nil {
			return q, fmt.Errorf("invalid --until: %w", err)
		}
	}
	if q.Limit < 0 || q.Offset < 0 {
		return q, fmt.Errorf("limit and offset must not be negative")
	}
	return q, nil
}

func parseDeliveryLogTime(value string) (time.Time, error) {
	layouts := []string{
		time.RFC3339,
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	var lastErr error
	for _, layout := range layouts {
		parsed, err := time.Parse(layout, value)
		if err == nil {
			return parsed, nil
		}
		lastErr = err
	}
	return time.Time{}, lastErr
}

func printDeliveryLogTable(w io.Writer, messages []deliverylog.Message, total int, q deliverylog.Query) error {
	if len(messages) == 0 {
		_, err := fmt.Fprintln(w, "No matching delivery records.")
		return err
	}

	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	if _, err := fmt.Fprintln(tw, "TIME\tMSG_ID\tSENDER\tRESULT\tCATEGORY\tCODE\tRECIPIENTS"); err != nil {
		return err
	}
	for _, msg := range messages {
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			msg.Time.Local().Format("2006-01-02 15:04:05"),
			msg.MessageID,
			msg.Sender,
			msg.Status,
			msg.Category,
			deliveryLogCode(msg.Code, msg.EnhancedCode),
			formatDeliveryRecipients(msg.Recipients),
		); err != nil {
			return err
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	if _, err := fmt.Fprintf(w, "\nShowing %d of %d matching messages", len(messages), total); err != nil {
		return err
	}
	if q.Limit > 0 && len(messages) == q.Limit && q.Offset == 0 {
		if _, err := fmt.Fprint(w, " (use --offset to page)"); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintln(w, ".")
	return err
}

func formatDeliveryRecipients(recipients []deliverylog.RecipientResult) string {
	parts := make([]string, 0, len(recipients))
	for _, recipient := range recipients {
		part := recipient.Address
		if recipient.Status != deliverylog.StatusSuccess && recipient.Status != "" {
			part += " [" + string(recipient.Status)
			if recipient.Category != "" {
				part += "/" + string(recipient.Category)
			}
			part += "]"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ")
}

func deliveryLogCode(code int, enhanced string) string {
	if code == 0 && enhanced == "" {
		return "-"
	}
	if code == 0 {
		return enhanced
	}
	if enhanced == "" {
		return fmt.Sprintf("%d", code)
	}
	return fmt.Sprintf("%d %s", code, enhanced)
}

type deliveryLogJSONOutput struct {
	Total    int                   `json:"total"`
	Limit    int                   `json:"limit"`
	Offset   int                   `json:"offset"`
	Messages []deliverylog.Message `json:"messages"`
}

func printDeliveryLogJSON(w io.Writer, messages []deliverylog.Message, total int, q deliverylog.Query, pretty bool) error {
	if pretty {
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", "  ")
		return encoder.Encode(deliveryLogJSONOutput{
			Total:    total,
			Limit:    q.Limit,
			Offset:   q.Offset,
			Messages: messages,
		})
	}
	encoder := json.NewEncoder(w)
	for _, msg := range messages {
		if err := encoder.Encode(msg); err != nil {
			return err
		}
	}
	return nil
}
