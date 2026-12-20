package horizon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

func addClientFlags(cmd *cobra.Command) {
	pf := cmd.PersistentFlags()
	pf.String("url", "http://127.0.0.1:8090", "Base URL of the Horizon HTTP server (when running against 'serve')")
	pf.Bool("local", false, "Execute directly against local horizon.db in-process without requiring 'serve'")
	pf.String("data-root", "", "Local data root directory for serverless execution (default $MNEMON_HORIZON_DATA_ROOT or ~/.local/share/mnemon-horizon)")
	pf.String("memory-config", "", "Optional path to memory-config.json for serverless LLM operations")
	pf.String("auth-key-env", "HORIZON_API_KEY", "Environment variable holding the Horizon API key or restricted user token")
	pf.String("user-id", "", "Workspace / tenant user ID (optional when using a restricted hz_u1_ token)")
	pf.String("state-dir", "", "Directory for local op recovery journal (default $MNEMON_HORIZON_STATE_DIR or ~/.local/state/mnemon/horizon)")
}

func stringFlag(cmd *cobra.Command, name string) string {
	v, _ := cmd.Flags().GetString(name)
	if v == "" {
		v, _ = cmd.InheritedFlags().GetString(name)
	}
	return v
}

func resolveCommandStateDir(cmd *cobra.Command) (string, error) {
	return resolveStateDir(stringFlag(cmd, "state-dir"))
}

func resolvePayloadUserID(cmd *cobra.Command, payload map[string]any) string {
	if payload != nil {
		if u, ok := payload["userId"].(string); ok && strings.TrimSpace(u) != "" {
			return strings.TrimSpace(u)
		}
	}
	return strings.TrimSpace(stringFlag(cmd, "user-id"))
}

func callHorizonRaw(ctx context.Context, cmd *cobra.Command, method, route string, payload map[string]any, tokenEnvFlag string) ([]byte, error) {
	useLocal, absDataRoot, baseURL, modeErr := resolveTargetMode(ctx, cmd, tokenEnvFlag)
	if modeErr != nil {
		return nil, modeErr
	}
	targetJournalURL := effectiveTargetJournalURL(useLocal, absDataRoot, baseURL)

	envName := stringFlag(cmd, tokenEnvFlag)
	token := ""
	if envName != "" {
		token = os.Getenv(envName)
	}
	if payload != nil && (method == http.MethodPost || method == http.MethodPut || method == http.MethodDelete) {
		action, target, supportsOpID := routeOperationMeta(route, payload)
		if supportsOpID {
			opID := ""
			if v, ok := payload["opId"].(string); ok && strings.TrimSpace(v) != "" {
				opID = strings.TrimSpace(v)
			} else {
				opID = newClientOpID(action)
				payload["opId"] = opID
			}
			stateDir, sErr := resolveCommandStateDir(cmd)
			if sErr != nil {
				return nil, sErr
			}
			if err := appendJournalEntry(stateDir, localJournalEntry{
				OpID:          opID,
				ServerURL:     targetJournalURL,
				UserID:        resolvePayloadUserID(cmd, payload),
				Action:        action,
				Target:        target,
				RequestDigest: computePayloadDigest(payload),
			}); err != nil {
				return nil, fmt.Errorf("persist pre-flight op journal: %w", err)
			}
		}
	}
	var bodyReader io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	if useLocal {
		return executeInProcessHorizon(ctx, cmd, absDataRoot, method, route, bodyReader, payload != nil, tokenEnvFlag)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, strings.TrimRight(baseURL, "/")+route, bodyReader)
	if err != nil {
		return nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return respBody, nil
}

func callHorizonJSON(ctx context.Context, cmd *cobra.Command, method, route string, payload map[string]any, tokenEnvFlag string) error {
	respBody, err := callHorizonRaw(ctx, cmd, method, route, payload, tokenEnvFlag)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(cmd.OutOrStdout(), strings.TrimSpace(string(respBody)))
	return err
}

func attachUserID(cmd *cobra.Command, body map[string]any) {
	uid := strings.TrimSpace(stringFlag(cmd, "user-id"))
	if uid == "" {
		uid = strings.TrimSpace(os.Getenv("MNEMON_HORIZON_USER_ID"))
	}
	if uid == "" {
		envName := stringFlag(cmd, "auth-key-env")
		if envName == "" || !strings.HasPrefix(strings.TrimSpace(os.Getenv(envName)), "hz_u1_") {
			uid = "local"
		}
	}
	if uid != "" {
		body["userId"] = uid
	}
}

func readInputText(cmd *cobra.Command, fileFlag string) (string, error) {
	if fileFlag == "-" {
		raw, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 4<<20))
		if err != nil {
			return "", err
		}
		return string(raw), nil
	}
	raw, err := os.ReadFile(fileFlag)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func newWriteCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "write [text]",
		Short: "Atomically write or update sparse records with locator & contentHash (POST /v1/write)",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			sourceID, _ := cmd.Flags().GetString("source")
			recID, _ := cmd.Flags().GetString("id")
			role, _ := cmd.Flags().GetString("role")
			title, _ := cmd.Flags().GetString("title")
			locator, _ := cmd.Flags().GetString("locator")
			contentHash, _ := cmd.Flags().GetString("content-hash")
			eventAt, _ := cmd.Flags().GetString("event-at")
			filePath, _ := cmd.Flags().GetString("file")
			jsonlPath, _ := cmd.Flags().GetString("jsonl")
			opID, _ := cmd.Flags().GetString("op-id")

			body := map[string]any{}
			attachUserID(cmd, body)
			if sourceID != "" {
				body["sourceId"] = sourceID
			}
			if opID != "" {
				body["opId"] = opID
			}
			if jsonlPath != "" {
				raw, err := readInputText(cmd, jsonlPath)
				if err != nil {
					return err
				}
				body["jsonl"] = raw
				return callHorizonJSON(cmd.Context(), cmd, http.MethodPost, "/v1/write", body, "auth-key-env")
			}

			content := strings.TrimSpace(strings.Join(args, " "))
			if filePath != "" {
				raw, err := readInputText(cmd, filePath)
				if err != nil {
					return err
				}
				content = raw
			}
			if strings.TrimSpace(content) == "" {
				return errors.New("write requires text argument, --file, or --jsonl")
			}
			body["content"] = content
			if recID != "" {
				body["id"] = recID
			}
			if role != "" {
				body["role"] = role
			}
			if title != "" {
				body["title"] = title
			}
			if locator != "" {
				body["locator"] = locator
			}
			if contentHash != "" {
				body["contentHash"] = contentHash
			}
			if eventAt != "" {
				body["eventAt"] = eventAt
			}
			return callHorizonJSON(cmd.Context(), cmd, http.MethodPost, "/v1/write", body, "auth-key-env")
		},
	}
	addClientFlags(cmd)
	cmd.Flags().String("source", "", "Target source ID")
	cmd.Flags().String("id", "", "Record ID")
	cmd.Flags().String("role", "", "Speaker role (user|assistant|system|document)")
	cmd.Flags().String("title", "", "Optional record title")
	cmd.Flags().String("locator", "", "Stable logical locator (e.g. message_uid)")
	cmd.Flags().String("content-hash", "", "Optional SHA-256 content hash verification")
	cmd.Flags().String("event-at", "", "RFC3339 timestamp")
	cmd.Flags().String("file", "", "Read record content from file path or '-' for stdin")
	cmd.Flags().String("jsonl", "", "Read batch JSONL records from file path or '-' for stdin")
	cmd.Flags().String("op-id", "", "Optional idempotent operation ID")
	return cmd
}

func newConsolidateCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "consolidate",
		Short: "Consolidate pending records into structured threads, facts, and hz_* views (POST /v1/consolidate)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			sourceID, _ := cmd.Flags().GetString("source")
			sourceIDs, _ := cmd.Flags().GetStringSlice("sources")
			opID, _ := cmd.Flags().GetString("op-id")
			body := map[string]any{}
			attachUserID(cmd, body)
			if sourceID != "" {
				body["sourceId"] = sourceID
			}
			if len(sourceIDs) > 0 {
				body["sourceIds"] = sourceIDs
			}
			if opID != "" {
				body["opId"] = opID
			}
			return callHorizonJSON(cmd.Context(), cmd, http.MethodPost, "/v1/consolidate", body, "auth-key-env")
		},
	}
	addClientFlags(cmd)
	cmd.Flags().String("source", "", "Source ID to consolidate")
	cmd.Flags().StringSlice("sources", nil, "Optional multiple source IDs")
	cmd.Flags().String("op-id", "", "Optional idempotent operation ID")
	return cmd
}

func newSearchCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "search [query]",
		Short: "Run grounded Horizon search (POST /v1/search)",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			queryFlag, _ := cmd.Flags().GetString("query")
			query := strings.TrimSpace(queryFlag)
			if query == "" {
				query = strings.TrimSpace(strings.Join(args, " "))
			}
			if query == "" {
				return errors.New("search requires a query argument or --query")
			}
			sources, _ := cmd.Flags().GetStringSlice("source")
			recent, _ := cmd.Flags().GetStringSlice("recent")
			topK, _ := cmd.Flags().GetInt("top-k")
			maxChars, _ := cmd.Flags().GetInt("max-characters")
			opID, _ := cmd.Flags().GetString("op-id")

			body := map[string]any{"query": query}
			attachUserID(cmd, body)
			if len(sources) > 0 {
				body["sourceIds"] = sources
			}
			if len(recent) > 0 {
				body["recent"] = recent
			}
			if topK > 0 {
				body["topK"] = topK
			}
			if maxChars > 0 {
				body["maxCharacters"] = maxChars
			}
			if opID != "" {
				body["opId"] = opID
			}
			return callHorizonJSON(cmd.Context(), cmd, http.MethodPost, "/v1/search", body, "auth-key-env")
		},
	}
	addClientFlags(cmd)
	cmd.Flags().String("query", "", "Query string")
	cmd.Flags().StringSlice("source", nil, "Restrict search to one or more source IDs")
	cmd.Flags().StringSlice("recent", nil, "Optional recent conversation turns for co-reference resolution")
	cmd.Flags().Int("top-k", 0, "Maximum evidence items to return")
	cmd.Flags().Int("max-characters", 0, "Unicode character budget (256..16000)")
	cmd.Flags().String("op-id", "", "Optional durable operation ID")
	return cmd
}

func newResolveCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "resolve <chunk-id...>",
		Short: "Zero-model citation quote resolution and hash verification (POST /v1/resolve)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			expandCtx, _ := cmd.Flags().GetBool("expand-context")
			neighbors, _ := cmd.Flags().GetInt("neighbors")
			maxChars, _ := cmd.Flags().GetInt("max-chars")

			body := map[string]any{
				"chunkIds":      args,
				"expandContext": expandCtx,
			}
			attachUserID(cmd, body)
			if neighbors > 0 {
				body["neighborChunks"] = neighbors
			}
			if maxChars > 0 {
				body["maxExpandChars"] = maxChars
			}
			return callHorizonJSON(cmd.Context(), cmd, http.MethodPost, "/v1/resolve", body, "auth-key-env")
		},
	}
	addClientFlags(cmd)
	cmd.Flags().Bool("expand-context", false, "Stitch neighboring chunks around each cited record")
	cmd.Flags().Int("neighbors", 2, "Neighboring chunks to stitch when expanding")
	cmd.Flags().Int("max-chars", 4000, "Maximum characters in expanded context")
	return cmd
}

func newOpCommand() *cobra.Command {
	group := &cobra.Command{
		Use:   "op",
		Short: "Inspect and recover durable operations (GET /v1/operations/{opId})",
	}
	addClientFlags(group)

	queryRemoteOp := func(cmd *cobra.Command, opID string, includeResult bool) ([]byte, error) {
		q := url.Values{}
		body := map[string]any{}
		attachUserID(cmd, body)
		if u, ok := body["userId"].(string); ok && u != "" {
			q.Set("userId", u)
		}
		if includeResult {
			q.Set("includeResult", "true")
		}
		route := "/v1/operations/" + url.PathEscape(opID)
		if encoded := q.Encode(); encoded != "" {
			route += "?" + encoded
		}
		return callHorizonRaw(cmd.Context(), cmd, http.MethodGet, route, nil, "auth-key-env")
	}

	getCmd := &cobra.Command{
		Use:   "get <opId>",
		Short: "Look up an operation status by opId",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			includeResult, _ := cmd.Flags().GetBool("include-result")
			raw, err := queryRemoteOp(cmd, strings.TrimSpace(args[0]), includeResult)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), strings.TrimSpace(string(raw)))
			return err
		},
	}
	getCmd.Flags().Bool("include-result", true, "Include result payload when succeeded")

	lastCmd := &cobra.Command{
		Use:   "last",
		Short: "Locate the latest pre-flight journaled operation and fetch its receipt",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			action, _ := cmd.Flags().GetString("action")
			target, _ := cmd.Flags().GetString("target")
			includeResult, _ := cmd.Flags().GetBool("include-result")
			localOnly, _ := cmd.Flags().GetBool("local-only")

			stateDir, err := resolveCommandStateDir(cmd)
			if err != nil {
				return err
			}
			uid := strings.TrimSpace(stringFlag(cmd, "user-id"))
			useLocal, absDR, bURL, mErr := resolveTargetMode(cmd.Context(), cmd, "auth-key-env")
			if mErr != nil {
				return mErr
			}
			entry, found, err := findLastJournalEntry(stateDir, effectiveTargetJournalURL(useLocal, absDR, bURL), uid, action, target)
			if err != nil {
				return err
			}
			if !found {
				return errors.New("no matching entry found in local ops journal")
			}
			if localOnly {
				out, _ := json.Marshal(map[string]any{
					"opId":    entry.OpID,
					"journal": entry,
				})
				_, err = fmt.Fprintln(cmd.OutOrStdout(), string(out))
				return err
			}
			raw, err := queryRemoteOp(cmd, entry.OpID, includeResult)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), strings.TrimSpace(string(raw)))
			return err
		},
	}
	lastCmd.Flags().String("action", "", "Filter by action")
	lastCmd.Flags().String("target", "", "Filter by target")
	lastCmd.Flags().Bool("include-result", true, "Include result payload when succeeded")
	lastCmd.Flags().Bool("local-only", false, "Print local journal entry without querying server")

	group.AddCommand(getCmd, lastCmd)
	return group
}

func addAdminClientFlags(cmd *cobra.Command) {
	pf := cmd.PersistentFlags()
	pf.String("url", "http://127.0.0.1:8091", "Base URL of the Horizon admin listener")
	pf.Bool("local", false, "Execute directly against local data root in-process")
	pf.String("data-root", "", "Local data root directory for serverless admin token operations")
	pf.String("memory-config", "", "Optional path to memory-config.json")
	pf.String("admin-token-env", "HORIZON_ADMIN_TOKEN", "Environment variable holding the admin bearer token")
}

func newAdminCommand() *cobra.Command {
	group := &cobra.Command{
		Use:   "admin",
		Short: "Operator token management and runtime status inspection",
	}

	tokenCmd := &cobra.Command{
		Use:   "token",
		Short: "Generate an admin bearer token, or issue/list/revoke restricted user tokens",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var buf [32]byte
			if _, err := rand.Read(buf[:]); err != nil {
				return err
			}
			_, err := fmt.Fprintln(cmd.OutOrStdout(), hex.EncodeToString(buf[:]))
			return err
		},
	}
	addAdminClientFlags(tokenCmd)

	issueCmd := &cobra.Command{
		Use:   "issue",
		Short: "Issue a restricted user-bound token",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			userID, _ := cmd.Flags().GetString("user-id")
			label, _ := cmd.Flags().GetString("label")
			scopes, _ := cmd.Flags().GetStringSlice("scope")
			if strings.TrimSpace(userID) == "" {
				return errors.New("--user-id is required")
			}
			body := map[string]any{"userId": userID}
			if label != "" {
				body["label"] = label
			}
			if len(scopes) > 0 {
				body["scopes"] = scopes
			}
			return callHorizonJSON(cmd.Context(), cmd, http.MethodPost, "/v1/admin/tokens", body, "admin-token-env")
		},
	}
	issueCmd.Flags().String("user-id", "", "Bound tenant user ID (required)")
	issueCmd.Flags().String("label", "", "Human-readable token label")
	issueCmd.Flags().StringSlice("scope", nil, "Token scopes (subset of sources,views,operations; default all)")

	listTokensCmd := &cobra.Command{
		Use:   "list",
		Short: "List active restricted user tokens",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return callHorizonJSON(cmd.Context(), cmd, http.MethodGet, "/v1/admin/tokens", nil, "admin-token-env")
		},
	}

	revokeCmd := &cobra.Command{
		Use:   "revoke <token-id>",
		Short: "Revoke a restricted user token by tokenId",
		Args:  cobra.RangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			tid, _ := cmd.Flags().GetString("token-id")
			if len(args) == 1 {
				tid = args[0]
			}
			if strings.TrimSpace(tid) == "" {
				return errors.New("token-id is required")
			}
			route := "/v1/admin/tokens?tokenId=" + url.QueryEscape(tid)
			return callHorizonJSON(cmd.Context(), cmd, http.MethodDelete, route, nil, "admin-token-env")
		},
	}
	revokeCmd.Flags().String("token-id", "", "Token ID to revoke")
	tokenCmd.AddCommand(issueCmd, listTokensCmd, revokeCmd)

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Read runtime server status (/v1/admin/status)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return callHorizonJSON(cmd.Context(), cmd, http.MethodGet, "/v1/admin/status", nil, "admin-token-env")
		},
	}
	addAdminClientFlags(statusCmd)

	group.AddCommand(tokenCmd, statusCmd)
	return group
}
