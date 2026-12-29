package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sharpintelligence/doorstep/internal/config"
)

const (
	flagTo                       = "to"
	flagConfirmMigrationRollback = "confirm-migration-rollback"
)

type rollbackBody struct {
	ToDeploymentNumber       *int64 `json:"to_deployment_number,omitempty"`
	Reason                   string `json:"reason,omitempty"`
	ConfirmMigrationRollback bool   `json:"confirm_migration_rollback,omitempty"`
}

type blockCommitInfo struct {
	Repository string `json:"repository"`
	SHA        string `json:"sha"`
}

type blockFileInfo struct {
	Path    string `json:"path"`
	Deleted bool   `json:"deleted"`
}

type blockInfo struct {
	ID            int64            `json:"id"`
	App           string           `json:"app"`
	Digest        string           `json:"digest"`
	Commit        *blockCommitInfo `json:"commit"`
	Files         []blockFileInfo  `json:"files"`
	Reason        string           `json:"reason"`
	CreatedBy     string           `json:"created_by"`
	CreatedAt     time.Time        `json:"created_at"`
	RecordedInGit bool             `json:"recorded_in_git"`
	Retired       bool             `json:"retired"`
	RetiredBy     int64            `json:"retired_by_number"`
}

type rollbackInfo struct {
	Deployment deploymentInfo   `json:"deployment"`
	RolledBack deploymentInfo   `json:"rolled_back"`
	To         deploymentInfo   `json:"to"`
	Block      *blockInfo       `json:"block"`
	Cancelled  []int64          `json:"cancelled_numbers"`
	Migrations []deploymentInfo `json:"migrations"`
}

func (b blockInfo) subject() string {
	switch {
	case b.Digest != "" && b.Commit != nil:
		return b.Digest + " (commit " + b.Commit.SHA + ")"
	case b.Digest != "":
		return b.Digest
	case b.Commit != nil && len(b.Files) > 0:
		return "the change of commit " + b.Commit.SHA + " to " + b.files()
	case b.Commit != nil:
		return "commit " + b.Commit.SHA
	default:
		return "block " + strconv.FormatInt(b.ID, 10)
	}
}

func (b blockInfo) files() string {
	paths := make([]string, 0, len(b.Files))
	for _, f := range b.Files {
		path := printable(f.Path)
		if f.Deleted {
			path += " (deleted)"
		}
		paths = append(paths, path)
	}
	return strings.Join(paths, ", ")
}

func newRollbackCommand(lookupEnv LookupEnv) *cobra.Command {
	var server, reason, output, to string
	var confirmMigration bool
	cmd := &cobra.Command{
		Use:   "rollback <app> [--to <number>] [--reason <text>] [--confirm-migration-rollback]",
		Short: "Roll an app back to its previous good version",
		Long: "Roll an app back to its previous good version. doorstep queues a rollback deployment ahead of every other deploy, " +
			"which re-pins the digest of the last successful deployment through the normal deploy path (for a promoted app, writes its content to deploy/<app>), cancels the deploy in flight, " +
			"and blocks the version it replaces so it is not deployed again automatically. Use --to to pick an earlier successful deployment by its number in the app, as the app page and doorstep deployments show it (7 or #7). " +
			"Before deployments were numbered per app, --to took the deployment's id; it now always means the number. " +
			"Remove the block with doorstep unblock. A rollback that would undo a release flagged as not safely reversible (see migrations in the configuration) " +
			"is refused until you confirm it with --confirm-migration-rollback, since the earlier version may not work with what that release changed.",
		Example: "  doorstep rollback blog\n" +
			"  doorstep rollback blog --to 7 --reason \"checkout errors\"\n" +
			"  doorstep rollback blog --to '#7' --confirm-migration-rollback",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app := args[0]
			if err := config.ValidateAppName(app); err != nil {
				return fmt.Errorf("app name: %w", err)
			}
			if err := validateOutput(output); err != nil {
				return err
			}
			body := rollbackBody{Reason: strings.TrimSpace(reason), ConfirmMigrationRollback: confirmMigration}
			if cmd.Flags().Changed(flagTo) {
				number, err := parseDeploymentNumber(to)
				if err != nil {
					return fmt.Errorf("--%s: %w", flagTo, err)
				}
				body.ToDeploymentNumber = &number
			}
			client, err := newAPIClient(cmd.Flags().Changed, server, lookupEnv)
			if err != nil {
				return err
			}
			var raw json.RawMessage
			if err := client.do(cmd.Context(), http.MethodPost, "/api/v1/apps/"+app+"/rollback", body, &raw); err != nil {
				return err
			}
			if output == outputJSON {
				return writeIndentedJSON(cmd.OutOrStdout(), raw)
			}
			var result rollbackInfo
			if err := json.Unmarshal(raw, &result); err != nil {
				return fmt.Errorf("decode response: %w", err)
			}
			return writeRollback(cmd.OutOrStdout(), app, result)
		},
	}
	flags := cmd.Flags()
	addServerFlag(flags, &server)
	flags.StringVar(&to, flagTo, "", "roll back to the successful deployment with this number in the app (7 or #7) instead of the previous one")
	flags.StringVar(&reason, flagReason, "", "why the version is rolled back; recorded on the block")
	flags.BoolVar(&confirmMigration, flagConfirmMigrationRollback, false, "confirm a rollback across releases flagged as not safely reversible")
	flags.StringVarP(&output, flagOutput, "o", outputTable, "output format: table or json")
	return cmd
}

func writeRollback(out io.Writer, app string, r rollbackInfo) error {
	version := r.Deployment.Image.Repository + "@" + shortDigest(r.Deployment.Image.Digest)
	switch {
	case len(r.Deployment.Images) > 0:
		references := make([]string, 0, len(r.Deployment.Images))
		for _, image := range r.Deployment.Images {
			references = append(references, printable(image.Repository)+"@"+shortDigest(printable(image.Digest)))
		}
		version = "images " + strings.Join(references, ", ")
	case r.Deployment.Image.Repository == "":
		version = "the content of " + printable(r.Deployment.Commit.Repository) + "@" + shortSHA(printable(r.Deployment.Commit.SHA))
	}
	if r.To.Number > 0 {
		version = numberText(r.To.Number) + " (id " + strconv.FormatInt(r.To.ID, 10) + "), " + version
	}
	line := fmt.Sprintf("rollback %s queued for %s: %s (reverting deployment %s)", numberText(r.Deployment.Number), app, version, numberText(r.RolledBack.Number))
	if r.Block != nil {
		line += "; blocked " + r.Block.subject()
	}
	if len(r.Cancelled) > 0 {
		ids := make([]string, 0, len(r.Cancelled))
		for _, number := range r.Cancelled {
			ids = append(ids, numberText(number))
		}
		line += "; cancelled " + strings.Join(ids, ", ")
	}
	if len(r.Migrations) > 0 {
		ids := make([]string, 0, len(r.Migrations))
		for _, d := range r.Migrations {
			ids = append(ids, numberText(d.Number))
		}
		word := "deployment "
		if len(ids) > 1 {
			word = "deployments "
		}
		line += "; confirmed rollback across " + word + strings.Join(ids, ", ") + ", flagged as not safely reversible"
	}
	_, err := fmt.Fprintln(out, line)
	return err
}
