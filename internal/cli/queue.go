package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/sharpintelligence/doorstep/internal/config"
)

type queueWaitInfo struct {
	Message string `json:"message"`
}

type queueEntryInfo struct {
	Position         int            `json:"position"`
	DeploymentNumber int64          `json:"deployment_number"`
	Environment      string         `json:"environment"`
	Kind             string         `json:"kind"`
	State            string         `json:"state"`
	Priority         string         `json:"priority"`
	CommitSHA        string         `json:"commit_sha"`
	RequestedBy      string         `json:"requested_by"`
	EnqueuedAt       time.Time      `json:"enqueued_at"`
	InFlight         bool           `json:"in_flight"`
	WaitingFor       *queueWaitInfo `json:"waiting_for"`
}

type queueInfo struct {
	Entries []queueEntryInfo `json:"entries"`
}

func newQueueCommand(lookupEnv LookupEnv) *cobra.Command {
	var server, output string
	cmd := &cobra.Command{
		Use:   "queue <app>",
		Short: "List an app's unfinished deployments in run order and what the next one waits for",
		Long: "List the deployments of an app that have not finished, in the order they run. The next queued deployment shows what holds it: " +
			"a lock or global freeze, a before gate waiting for its next check, or another app's deployment sharing its Argo CD Application. " +
			"With -o json the output is the API response.",
		Example: "  doorstep queue blog\n  doorstep queue blog -o json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app := args[0]
			if err := config.ValidateAppName(app); err != nil {
				return fmt.Errorf("app name: %w", err)
			}
			if err := validateOutput(output); err != nil {
				return err
			}
			client, err := newAPIClient(cmd.Flags().Changed, server, lookupEnv)
			if err != nil {
				return err
			}
			var raw json.RawMessage
			if err := client.do(cmd.Context(), http.MethodGet, "/api/v1/apps/"+app+"/queue", nil, &raw); err != nil {
				return err
			}
			if output == outputJSON {
				return writeIndentedJSON(cmd.OutOrStdout(), raw)
			}
			var q queueInfo
			if err := json.Unmarshal(raw, &q); err != nil {
				return fmt.Errorf("decode response: %w", err)
			}
			return writeQueueTable(cmd.OutOrStdout(), app, q.Entries)
		},
	}
	addServerFlag(cmd.Flags(), &server)
	cmd.Flags().StringVarP(&output, flagOutput, "o", outputTable, "output format: table or json")
	return cmd
}

func waitText(w *queueWaitInfo) string {
	if w == nil {
		return ""
	}
	return printable(w.Message)
}

func writeQueueTable(out io.Writer, app string, entries []queueEntryInfo) error {
	if len(entries) == 0 {
		_, err := fmt.Fprintf(out, "nothing queued for %s\n", app)
		return err
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "POS\tNUMBER\tENVIRONMENT\tKIND\tSTATE\tPRIORITY\tCOMMIT\tBY\tENQUEUED\tWAITING FOR")
	for _, e := range entries {
		state := valueOrDash(printable(e.State))
		if e.InFlight {
			state += " (in flight)"
		}
		_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			e.Position, valueOrDash(numberText(e.DeploymentNumber)), valueOrDash(printable(e.Environment)), valueOrDash(printable(e.Kind)), state,
			valueOrDash(printable(e.Priority)), valueOrDash(shortSHA(printable(e.CommitSHA))), valueOrDash(printable(e.RequestedBy)),
			e.EnqueuedAt.UTC().Format(time.RFC3339), valueOrDash(waitText(e.WaitingFor)))
	}
	return w.Flush()
}
