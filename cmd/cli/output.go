package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
	sigsyaml "sigs.k8s.io/yaml"
)

const (
	outputTable  = "table"
	outputJSON   = "json"
	outputYAML   = "yaml"
	cliQueryTrue = "true"
)

type outputFormatValue string

func (v *outputFormatValue) String() string { return string(*v) }

func (v *outputFormatValue) Type() string { return "string" }

func (v *outputFormatValue) Set(raw string) error {
	format, err := parseOutputFormat(raw)
	if err != nil {
		return err
	}
	*v = outputFormatValue(format)
	return nil
}

func addOutputFlag(cmd *cobra.Command, defaultValue string) {
	format := outputFormatValue(defaultValue)
	cmd.Flags().VarP(&format, "output", "o", "Output format: table, json, yaml")
	_ = cmd.RegisterFlagCompletionFunc("output", completeOutputFormat)
}

func completeOutputFormat(_ *cobra.Command, _ []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	return completeWithPrefix(toComplete, outputTable, outputJSON, outputYAML), cobra.ShellCompDirectiveNoFileComp
}

func completeWithPrefix(prefix string, values ...string) []string {
	if prefix == "" {
		return values
	}
	filtered := make([]string, 0, len(values))
	for _, value := range values {
		if strings.HasPrefix(value, prefix) {
			filtered = append(filtered, value)
		}
	}
	return filtered
}

func outputFormat(cmd *cobra.Command) (string, error) {
	format, _ := cmd.Flags().GetString("output")
	return parseOutputFormat(format)
}

func parseOutputFormat(format string) (string, error) {
	format = strings.ToLower(strings.TrimSpace(format))
	if format == "" {
		format = outputTable
	}
	switch format {
	case outputTable, outputJSON, outputYAML:
		return format, nil
	default:
		return "", fmt.Errorf("unsupported output format %q (must be table, json, or yaml)", format)
	}
}

func printStructured(cmd *cobra.Command, value any) error {
	format, err := outputFormat(cmd)
	if err != nil {
		return err
	}
	if format == outputTable {
		return printListTable(cmd, value, printGenericTable)
	}
	return printStructuredTo(cmd.OutOrStdout(), format, value)
}

func printListTable(cmd *cobra.Command, value any, table func(*cobra.Command, any) error) error {
	if err := table(cmd, value); err != nil {
		return err
	}
	if cmd.Flags().Lookup("continue") == nil {
		return nil
	}
	list, _ := value.(map[string]any)
	if token := oneLine(nestedString(list, "metadata", "continue")); token != "" {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "More results are available; rerun with --continue %s for the next page.\n", token)
	}
	return nil
}

func printStructuredTo(w io.Writer, format string, value any) error {
	switch format {
	case outputJSON:
		out, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return fmt.Errorf("formatting json output: %w", err)
		}
		if _, err := fmt.Fprintln(w, string(out)); err != nil {
			return fmt.Errorf("writing json output: %w", err)
		}
	case outputYAML:
		out, err := sigsyaml.Marshal(value)
		if err != nil {
			return fmt.Errorf("formatting yaml output: %w", err)
		}
		if _, err := fmt.Fprint(w, string(out)); err != nil {
			return fmt.Errorf("writing yaml output: %w", err)
		}
	default:
		return fmt.Errorf("unsupported output format %q", format)
	}
	return nil
}

func printGenericTable(cmd *cobra.Command, value any) error {
	if _, isMap := value.(map[string]any); !isMap {
		if _, isSlice := value.([]any); !isSlice {
			if encoded, err := json.Marshal(value); err == nil {
				var generic any
				if json.Unmarshal(encoded, &generic) == nil {
					value = generic
				}
			}
		}
	}
	items := listItems(value)
	if len(items) == 0 {
		fmt.Fprintln(cmd.OutOrStdout(), "No resources found.") //nolint:errcheck
		return nil
	}
	rows := make([][]string, 0, len(items))
	for _, item := range items {
		rows = append(rows, []string{
			genericRowName(item),
			genericRowNamespace(item),
			genericRowStatus(item),
			genericRowTimestamp(item),
		})
	}
	headers := []string{"NAME", "NAMESPACE", "STATUS", "AGE"}
	columns := genericTableColumns(headers, rows)
	for _, row := range rows {
		row[3] = formatAge(row[3])
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, strings.Join(pickColumns(headers, columns), "\t")) //nolint:errcheck
	for _, row := range rows {
		cells := pickColumns(row, columns)
		for i := range cells {
			cells[i] = dash(cells[i])
		}
		fmt.Fprintln(w, strings.Join(cells, "\t")) //nolint:errcheck
	}
	return w.Flush()
}

func genericTableColumns(headers []string, rows [][]string) []int {
	columns := []int{0}
	for col := 1; col < len(headers); col++ {
		for _, row := range rows {
			if col < len(row) && strings.TrimSpace(row[col]) != "" {
				columns = append(columns, col)
				break
			}
		}
	}
	return columns
}

func pickColumns(row []string, columns []int) []string {
	picked := make([]string, 0, len(columns))
	for _, col := range columns {
		if col < len(row) {
			picked = append(picked, row[col])
		} else {
			picked = append(picked, "")
		}
	}
	return picked
}

const genericRowTitleLimit = 60

func sanitizeTerminalText(value string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, value)
}

func genericRowName(item map[string]any) string {
	name := firstString(item, "name", "id")
	if name == "" {
		name = nestedString(item, "metadata", "name")
	}
	if name == "" {
		name = firstString(item, "monitorName")
	}
	if number := firstString(item, "number"); number != "" {
		label := "#" + number
		if title := strings.TrimSpace(sanitizeTerminalText(firstString(item, "title"))); title != "" {
			if len(title) > genericRowTitleLimit {
				cut := genericRowTitleLimit
				for cut > 0 && !utf8.RuneStart(title[cut]) {
					cut--
				}
				title = strings.TrimSpace(title[:cut]) + "…"
			}
			label += " " + title
		}
		if name == "" {
			return label
		}
		return name + " " + label
	}
	return name
}

func genericRowNamespace(item map[string]any) string {
	namespace := firstString(item, cliNamespaceQuery, "monitorNamespace")
	if namespace == "" {
		namespace = nestedString(item, "metadata", cliNamespaceQuery)
	}
	return namespace
}

func genericRowStatus(item map[string]any) string {
	status := firstString(item, "phase", "status", "state")
	if status == "" {
		status = nestedString(item, "status", "phase")
	}
	if status == "" {
		if ready, ok := item["ready"].(bool); ok {
			if ready {
				status = "Ready"
			} else {
				status = "NotReady"
			}
		}
	}
	if status == "" {
		if statusMap, ok := item["status"].(map[string]any); ok {
			if ready, ok := statusMap["ready"].(bool); ok {
				if ready {
					status = "Ready"
				} else {
					status = "NotReady"
				}
			}
		}
	}
	if workflow := firstString(item, "workflowPhase"); workflow != "" && workflow != status {
		if status == "" {
			return workflow
		}
		return status + "/" + workflow
	}
	return status
}

func genericRowTimestamp(item map[string]any) string {
	age := firstString(item, "createdAt")
	if age == "" {
		age = nestedString(item, "metadata", "creationTimestamp")
	}
	if age == "" {
		age = firstString(item, "updatedAt", "lastSeenAt")
	}
	return age
}

func readFileOrStdin(path string) ([]byte, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("path is required")
	}
	if path == "-" {
		return io.ReadAll(os.Stdin)
	}
	return os.ReadFile(path)
}

func manifestJSON(path string) ([]byte, error) {
	data, err := readFileOrStdin(path)
	if err != nil {
		return nil, fmt.Errorf("reading file: %w", err)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("manifest is empty")
	}
	if json.Valid(trimmed) {
		return trimmed, nil
	}
	jsonBody, err := sigsyaml.YAMLToJSON(trimmed)
	if err != nil {
		return nil, fmt.Errorf("parsing manifest: %w", err)
	}
	return jsonBody, nil
}

func manifestMap(path string) (map[string]any, []byte, error) {
	body, err := manifestJSON(path)
	if err != nil {
		return nil, nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, nil, fmt.Errorf("parsing manifest: %w", err)
	}
	return m, body, nil
}

func manifestWithNamespaceJSON(cmd *cobra.Command, path, namespace string) ([]byte, error) {
	m, _, err := manifestMap(path)
	if err != nil {
		return nil, err
	}
	metadata, _ := m["metadata"].(map[string]any)
	metadataNS := ""
	if metadata != nil {
		metadataNS = strings.TrimSpace(anyString(metadata[cliNamespaceQuery]))
	}
	topLevelNS := strings.TrimSpace(anyString(m[cliNamespaceQuery]))
	if metadataNS != "" && topLevelNS != "" && metadataNS != topLevelNS {
		return nil, fmt.Errorf("manifest metadata.namespace %q does not match top-level namespace %q", metadataNS, topLevelNS)
	}
	manifestNS := strings.TrimSpace(manifestNamespace(m))
	selectedNS, selectedBy := explicitNamespace(cmd)
	if selectedNS != "" && manifestNS != "" && manifestNS != selectedNS {
		return nil, fmt.Errorf("manifest namespace %q does not match %s %q", manifestNS, selectedBy, selectedNS)
	}
	ensureManifestNamespace(m, namespace)
	body, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("marshaling manifest: %w", err)
	}
	return body, nil
}

func ensureManifestNamespace(m map[string]any, namespace string) {
	if strings.TrimSpace(namespace) == "" || m == nil {
		return
	}
	topLevelNS := strings.TrimSpace(anyString(m[cliNamespaceQuery]))
	metadata, _ := m["metadata"].(map[string]any)
	if metadata != nil {
		if strings.TrimSpace(anyString(metadata[cliNamespaceQuery])) == "" {
			if topLevelNS != "" {
				metadata[cliNamespaceQuery] = topLevelNS
			} else {
				metadata[cliNamespaceQuery] = namespace
			}
		}
		return
	}
	if topLevelNS == "" {
		m[cliNamespaceQuery] = namespace
	}
}

func manifestNamespace(m map[string]any) string {
	metadata, _ := m["metadata"].(map[string]any)
	if metadata != nil {
		if ns := strings.TrimSpace(anyString(metadata[cliNamespaceQuery])); ns != "" {
			return ns
		}
	}
	return anyString(m[cliNamespaceQuery])
}

func namespaceQueryForManifest(
	cmd *cobra.Command,
	clientNamespace string,
	manifest map[string]any,
) (map[string]string, error) {
	manifestNS := strings.TrimSpace(manifestNamespace(manifest))
	if manifestNS == "" {
		return nil, nil
	}
	selectedNS, selectedBy := explicitNamespace(cmd)
	if selectedNS != "" && selectedNS != manifestNS {
		return nil, fmt.Errorf("manifest namespace %q does not match %s %q", manifestNS, selectedBy, selectedNS)
	}
	if strings.TrimSpace(clientNamespace) != "" && selectedNS != "" && clientNamespace != manifestNS {
		return nil, fmt.Errorf("manifest namespace %q does not match selected namespace %q", manifestNS, clientNamespace)
	}
	return map[string]string{cliNamespaceQuery: manifestNS}, nil
}

func listItems(value any) []map[string]any {
	if value == nil {
		return nil
	}
	if m, ok := value.(map[string]any); ok {
		if raw, ok := m["items"]; ok {
			return anySliceToMaps(raw)
		}
		if raw, ok := m["data"]; ok {
			return anySliceToMaps(raw)
		}
		return []map[string]any{m}
	}
	return anySliceToMaps(value)
}

func anySliceToMaps(raw any) []map[string]any {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	items := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			items = append(items, m)
		}
	}
	return items
}

func firstString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if s := anyString(m[key]); s != "" {
			return s
		}
	}
	return ""
}

func nestedString(m map[string]any, keys ...string) string {
	cur := m
	for i, key := range keys {
		if i == len(keys)-1 {
			return anyString(cur[key])
		}
		next, ok := cur[key].(map[string]any)
		if !ok {
			return ""
		}
		cur = next
	}
	return ""
}

func anyString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	case float64:
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x))
		}
		return fmt.Sprintf("%g", x)
	case bool:
		return fmt.Sprintf("%t", x)
	default:
		return ""
	}
}

func dash(s string) string {
	if strings.TrimSpace(s) == "" || s == "<unknown>" {
		return "-"
	}
	return s
}

func metadataName(value any) string {
	m, ok := value.(map[string]any)
	if !ok {
		return ""
	}
	if s := firstString(m, "name", "id"); s != "" {
		return s
	}
	return nestedString(m, "metadata", "name")
}

func mergeQuery(base map[string]string, pairs ...string) map[string]string {
	q := map[string]string{}
	for k, v := range base {
		if v != "" {
			q[k] = v
		}
	}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			q[pairs[i]] = pairs[i+1]
		}
	}
	return q
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
