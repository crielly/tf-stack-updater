package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type planStatus string

const (
	planNoChanges  planStatus = "no_changes"
	planHasChanges planStatus = "has_changes"
	planFailed     planStatus = "failed"
)

type workspaceReport struct {
	Workspace       string
	InitialPlan     planStatus
	UpgradePlan     planStatus
	AppliedLocal    bool
	AppliedRemote   bool
	Notes           []string
	TerraformErrors []string
}

type options struct {
	RootDir     string
	TFVersion   string
	AutoApprove bool
	AssumeYes   bool
	DryRun      bool
	TFCToken    string
	TFCOrg      string
	TFCHost     string
}

func main() {
	opts := parseFlags()

	dirs, err := findStackDirs(opts.RootDir)
	if err != nil {
		fatal(err)
	}

	if len(dirs) == 0 {
		fmt.Println("No stack.tf files found.")
		return
	}

	fmt.Printf("Found %d stack directories.\n", len(dirs))

	for _, dir := range dirs {
		fmt.Printf("\n==> Processing stack directory: %s\n", dir)
		reports, err := processStackDir(dir, opts)
		if err != nil {
			fmt.Printf("Error processing %s: %v\n", dir, err)
			continue
		}
		printReports(dir, reports)
	}
}

func parseFlags() options {
	rootDir := flag.String("root", ".", "Root directory to scan for stack.tf")
	tfVersion := flag.String("tf-version", "1.14.3", "Terraform version to use")
	autoApprove := flag.Bool("auto-approve", false, "Pass -auto-approve to terraform apply")
	assumeYes := flag.Bool("assume-yes", false, "Assume yes for prompts (disables confirmation)")
	dryRun := flag.Bool("dry-run", false, "Print actions without running commands or writing files")
	tfcToken := flag.String("tfc-token", os.Getenv("TFC_TOKEN"), "Terraform Cloud/Enterprise token")
	tfcOrg := flag.String("tfc-org", os.Getenv("TFC_ORG"), "Terraform Cloud/Enterprise organization")
	tfcHost := flag.String("tfc-host", getenvDefault("TFC_HOST", "app.terraform.io"), "Terraform Cloud/Enterprise host")
	flag.Parse()

	return options{
		RootDir:     *rootDir,
		TFVersion:   *tfVersion,
		AutoApprove: *autoApprove,
		AssumeYes:   *assumeYes,
		DryRun:      *dryRun,
		TFCToken:    *tfcToken,
		TFCOrg:      *tfcOrg,
		TFCHost:     *tfcHost,
	}
}

func getenvDefault(name, value string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return value
}

func findStackDirs(root string) ([]string, error) {
	var dirs []string

	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if strings.EqualFold(d.Name(), "stack.tf") {
			dirs = append(dirs, filepath.Dir(path))
		}
		return nil
	})

	if err != nil {
		return nil, err
	}

	return dirs, nil
}

func processStackDir(dir string, opts options) ([]workspaceReport, error) {
	stackPath := filepath.Join(dir, "stack.tf")
	original, err := os.ReadFile(stackPath)
	if err != nil {
		return nil, err
	}

	backendBlock, backendType, backendIndent, ok := findBackendBlock(string(original))
	if !ok {
		return nil, fmt.Errorf("no backend block found in %s", stackPath)
	}

	if backendType == "" {
		return nil, fmt.Errorf("backend type missing in %s", stackPath)
	}

	if err := runTerraformInit(dir, opts); err != nil {
		return nil, err
	}

	workspaces, err := listTerraformWorkspaces(dir, opts)
	if err != nil {
		return nil, err
	}

	if len(workspaces) == 0 {
		return nil, fmt.Errorf("no Terraform workspaces found in %s", dir)
	}

	reports := make([]workspaceReport, 0, len(workspaces))
	for _, ws := range workspaces {
		report := workspaceReport{Workspace: ws}

		if err := selectTerraformWorkspace(dir, ws, opts); err != nil {
			report.InitialPlan = planFailed
			report.TerraformErrors = append(report.TerraformErrors, err.Error())
			reports = append(reports, report)
			continue
		}

		status, output, err := runTerraformPlan(dir, opts)
		report.InitialPlan = status
		if err != nil {
			report.TerraformErrors = append(report.TerraformErrors, output)
			reports = append(reports, report)
			continue
		}

		if status != planNoChanges {
			reports = append(reports, report)
			continue
		}

		tfcWorkspaceName, tfcOrg := resolveTFCWorkspace(backendBlock, ws, opts)
		if tfcWorkspaceName != "" && tfcOrg != "" {
			if err := changeExecutionMode(opts, tfcOrg, tfcWorkspaceName, "local"); err != nil {
				report.Notes = append(report.Notes, fmt.Sprintf("Failed to set execution mode local: %v", err))
			} else {
				report.Notes = append(report.Notes, "Execution mode set to local")
			}
		} else {
			report.Notes = append(report.Notes, "Skipping execution mode change (missing org or workspace name)")
		}

		localBackend := buildLocalBackendBlock(backendIndent)
		localContent, ok := replaceBackendBlock(string(original), localBackend)
		if !ok {
			return reports, errors.New("failed to replace backend block")
		}

		localContent = ensureRequiredVersion(localContent, opts.TFVersion)

		if err := writeFileIfChanged(stackPath, localContent, opts); err != nil {
			return reports, err
		}

		if err := runTerraformInitMigrate(dir, opts); err != nil {
			report.UpgradePlan = planFailed
			report.TerraformErrors = append(report.TerraformErrors, err.Error())
			reports = append(reports, report)
			continue
		}

		if err := runTFEnvUse(opts.TFVersion, dir, opts); err != nil {
			report.UpgradePlan = planFailed
			report.TerraformErrors = append(report.TerraformErrors, err.Error())
			reports = append(reports, report)
			continue
		}

		upgradeStatus, output, err := runTerraformPlan(dir, opts)
		report.UpgradePlan = upgradeStatus
		if err != nil {
			report.TerraformErrors = append(report.TerraformErrors, output)
			reports = append(reports, report)
			continue
		}

		if upgradeStatus == planNoChanges {
			if err := runTerraformApply(dir, opts); err != nil {
				report.TerraformErrors = append(report.TerraformErrors, err.Error())
			} else {
				report.AppliedLocal = true
			}
		}

		restoredContent := ensureRequiredVersion(string(original), opts.TFVersion)
		restoredContent, ok = replaceBackendBlock(restoredContent, backendBlock)
		if !ok {
			return reports, errors.New("failed to restore backend block")
		}

		if err := writeFileIfChanged(stackPath, restoredContent, opts); err != nil {
			return reports, err
		}

		if err := runTerraformInitMigrate(dir, opts); err != nil {
			report.TerraformErrors = append(report.TerraformErrors, err.Error())
			reports = append(reports, report)
			continue
		}

		if tfcWorkspaceName != "" && tfcOrg != "" {
			if err := changeExecutionMode(opts, tfcOrg, tfcWorkspaceName, "remote"); err != nil {
				report.Notes = append(report.Notes, fmt.Sprintf("Failed to set execution mode remote: %v", err))
			} else {
				report.Notes = append(report.Notes, "Execution mode set to remote")
			}
		}

		if err := runTerraformApply(dir, opts); err != nil {
			report.TerraformErrors = append(report.TerraformErrors, err.Error())
		} else {
			report.AppliedRemote = true
		}

		reports = append(reports, report)
	}

	return reports, nil
}

func printReports(dir string, reports []workspaceReport) {
	fmt.Printf("\nSummary for %s:\n", dir)
	for _, r := range reports {
		fmt.Printf("- Workspace: %s\n", r.Workspace)
		fmt.Printf("  Initial plan: %s\n", r.InitialPlan)
		if r.UpgradePlan != "" {
			fmt.Printf("  Upgrade plan: %s\n", r.UpgradePlan)
		}
		if r.AppliedLocal {
			fmt.Println("  Applied (local backend): yes")
		}
		if r.AppliedRemote {
			fmt.Println("  Applied (remote backend): yes")
		}
		for _, note := range r.Notes {
			fmt.Printf("  Note: %s\n", note)
		}
		for _, terr := range r.TerraformErrors {
			fmt.Printf("  Error: %s\n", terr)
		}
	}
}

func runTerraformInit(dir string, opts options) error {
	return runCommandWithPrompt(dir, opts, "Run terraform init", "terraform", "init", "-input=false")
}

func runTerraformInitMigrate(dir string, opts options) error {
	return runCommandWithPrompt(dir, opts, "Run terraform init -migrate-state", "terraform", "init", "-migrate-state", "-input=false")
}

func listTerraformWorkspaces(dir string, opts options) ([]string, error) {
	output, err := runCommandWithPromptOutput(dir, opts, "Run terraform workspace list", "terraform", "workspace", "list", "-no-color")
	if err != nil {
		return nil, err
	}

	var workspaces []string
	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		line = strings.TrimPrefix(line, "*")
		line = strings.TrimSpace(line)
		if line != "" {
			workspaces = append(workspaces, line)
		}
	}

	return workspaces, scanner.Err()
}

func selectTerraformWorkspace(dir, workspace string, opts options) error {
	return runCommandWithPrompt(dir, opts, fmt.Sprintf("Select terraform workspace %s", workspace), "terraform", "workspace", "select", workspace)
}

func runTerraformPlan(dir string, opts options) (planStatus, string, error) {
	output, exitCode, err := runCommandWithPromptExitCode(dir, opts, "Run terraform plan", "terraform", "plan", "-detailed-exitcode", "-input=false", "-no-color")
	if err != nil {
		return planFailed, output, err
	}

	switch exitCode {
	case 0:
		return planNoChanges, output, nil
	case 2:
		return planHasChanges, output, nil
	default:
		return planFailed, output, fmt.Errorf("terraform plan failed with exit code %d", exitCode)
	}
}

func runTerraformApply(dir string, opts options) error {
	args := []string{"apply"}
	if opts.AutoApprove {
		args = append(args, "-auto-approve")
	}
	return runCommandWithPrompt(dir, opts, "Run terraform apply", "terraform", args...)
}

func runTFEnvUse(version, dir string, opts options) error {
	return runCommandWithPrompt(dir, opts, fmt.Sprintf("Run tfenv use %s", version), "tfenv", "use", version)
}

func runCommandWithPrompt(dir string, opts options, prompt string, name string, args ...string) error {
	if opts.DryRun {
		fmt.Printf("[dry-run] %s: %s %s\n", prompt, name, strings.Join(args, " "))
		return nil
	}
	if !opts.AssumeYes {
		if !confirmPrompt(prompt) {
			return fmt.Errorf("user declined: %s", prompt)
		}
	}

	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = os.Environ()
	return cmd.Run()
}

func runCommandWithPromptOutput(dir string, opts options, prompt string, name string, args ...string) (string, error) {
	if opts.DryRun {
		fmt.Printf("[dry-run] %s: %s %s\n", prompt, name, strings.Join(args, " "))
		return "", nil
	}
	if !opts.AssumeYes {
		if !confirmPrompt(prompt) {
			return "", fmt.Errorf("user declined: %s", prompt)
		}
	}

	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func runCommandWithPromptExitCode(dir string, opts options, prompt string, name string, args ...string) (string, int, error) {
	if opts.DryRun {
		fmt.Printf("[dry-run] %s: %s %s\n", prompt, name, strings.Join(args, " "))
		return "", 0, nil
	}
	if !opts.AssumeYes {
		if !confirmPrompt(prompt) {
			return "", 1, fmt.Errorf("user declined: %s", prompt)
		}
	}

	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = os.Environ()
	output, err := cmd.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return string(output), exitErr.ExitCode(), nil
		}
		return string(output), 1, err
	}
	return string(output), 0, nil
}

func confirmPrompt(prompt string) bool {
	fmt.Printf("%s [y/N]: ", prompt)
	reader := bufio.NewReader(os.Stdin)
	response, _ := reader.ReadString('\n')
	response = strings.TrimSpace(strings.ToLower(response))
	return response == "y" || response == "yes"
}

func findBackendBlock(content string) (block string, backendType string, indent string, ok bool) {
	re := regexp.MustCompile(`backend\s+"([^"]+)"`)
	loc := re.FindStringSubmatchIndex(content)
	if loc == nil || len(loc) < 4 {
		return "", "", "", false
	}
	backendType = content[loc[2]:loc[3]]
	start := loc[0]
	braceIdx := strings.Index(content[loc[1]:], "{")
	if braceIdx == -1 {
		return "", "", "", false
	}
	braceIdx = loc[1] + braceIdx
	indent = leadingWhitespace(content, start)
	end := matchClosingBrace(content, braceIdx)
	if end == -1 {
		return "", "", "", false
	}
	block = content[start : end+1]
	return block, backendType, indent, true
}

func replaceBackendBlock(content, newBlock string) (string, bool) {
	re := regexp.MustCompile(`backend\s+"([^"]+)"`)
	loc := re.FindStringSubmatchIndex(content)
	if loc == nil || len(loc) < 4 {
		return content, false
	}
	start := loc[0]
	braceIdx := strings.Index(content[loc[1]:], "{")
	if braceIdx == -1 {
		return content, false
	}
	braceIdx = loc[1] + braceIdx
	end := matchClosingBrace(content, braceIdx)
	if end == -1 {
		return content, false
	}

	return content[:start] + newBlock + content[end+1:], true
}

func matchClosingBrace(content string, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(content); i++ {
		switch content[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func leadingWhitespace(content string, idx int) string {
	lineStart := strings.LastIndex(content[:idx], "\n")
	if lineStart == -1 {
		lineStart = 0
	} else {
		lineStart++
	}
	line := content[lineStart:idx]
	return regexp.MustCompile(`\S`).ReplaceAllString(line, "")
}

func buildLocalBackendBlock(indent string) string {
	return fmt.Sprintf("%sbackend \"local\" {}", indent)
}

func ensureRequiredVersion(content string, version string) string {
	re := regexp.MustCompile(`required_version\s*=\s*"[^"]+"`)
	req := fmt.Sprintf("required_version = \"= %s\"", version)
	if re.MatchString(content) {
		return re.ReplaceAllString(content, req)
	}

	terraformIdx := strings.Index(content, "terraform {")
	if terraformIdx == -1 {
		return content
	}

	lineEnd := strings.Index(content[terraformIdx:], "\n")
	if lineEnd == -1 {
		lineEnd = len(content) - terraformIdx
	}
	lineEnd += terraformIdx
	indent := leadingWhitespace(content, terraformIdx) + "  "
	insertion := "\n" + indent + req
	return content[:lineEnd] + insertion + content[lineEnd:]
}

func writeFileIfChanged(path string, content string, opts options) error {
	if opts.DryRun {
		fmt.Printf("[dry-run] write file %s\n", path)
		return nil
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

func resolveTFCWorkspace(backendBlock, terraformWorkspace string, opts options) (string, string) {
	org := opts.TFCOrg
	if org == "" {
		org = extractBackendOrganization(backendBlock)
	}
	if org == "" {
		return "", ""
	}

	if name := extractBackendWorkspaceName(backendBlock); name != "" {
		return name, org
	}

	if prefix := extractBackendWorkspacePrefix(backendBlock); prefix != "" {
		return prefix + terraformWorkspace, org
	}

	return terraformWorkspace, org
}

func extractBackendOrganization(block string) string {
	re := regexp.MustCompile(`organization\s*=\s*"([^"]+)"`)
	matches := re.FindStringSubmatch(block)
	if len(matches) == 2 {
		return matches[1]
	}
	return ""
}

func extractBackendWorkspaceName(block string) string {
	re := regexp.MustCompile(`(?s)workspaces\s*\{.*?name\s*=\s*"([^"]+)"`)
	matches := re.FindStringSubmatch(block)
	if len(matches) == 2 {
		return matches[1]
	}
	return ""
}

func extractBackendWorkspacePrefix(block string) string {
	re := regexp.MustCompile(`(?s)workspaces\s*\{.*?prefix\s*=\s*"([^"]+)"`)
	matches := re.FindStringSubmatch(block)
	if len(matches) == 2 {
		return matches[1]
	}
	return ""
}

func changeExecutionMode(opts options, org string, workspace string, mode string) error {
	if opts.TFCToken == "" {
		return errors.New("TFC token not set")
	}
	if opts.DryRun {
		fmt.Printf("[dry-run] set execution mode to %s for workspace %s/%s\n", mode, org, workspace)
		return nil
	}
	if !opts.AssumeYes {
		if !confirmPrompt(fmt.Sprintf("Set execution mode %s for %s/%s", mode, org, workspace)) {
			return errors.New("user declined execution mode change")
		}
	}

	client := &http.Client{Timeout: 30 * time.Second}
	workspaceID, err := fetchWorkspaceID(client, opts, org, workspace)
	if err != nil {
		return err
	}

	payload := map[string]any{
		"data": map[string]any{
			"type": "workspaces",
			"id":   workspaceID,
			"attributes": map[string]any{
				"execution-mode": mode,
			},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	url := fmt.Sprintf("https://%s/api/v2/workspaces/%s", opts.TFCHost, workspaceID)
	req, err := http.NewRequest(http.MethodPatch, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	setTFCHeaders(req, opts.TFCToken)

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("failed to set execution mode: %s", strings.TrimSpace(string(respBody)))
	}
	return nil
}

func fetchWorkspaceID(client *http.Client, opts options, org, workspace string) (string, error) {
	url := fmt.Sprintf("https://%s/api/v2/organizations/%s/workspaces/%s", opts.TFCHost, org, workspace)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	setTFCHeaders(req, opts.TFCToken)

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("failed to fetch workspace: %s", strings.TrimSpace(string(respBody)))
	}

	var payload struct {
		Data struct {
			ID string `json:"id"`
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return "", err
	}
	if payload.Data.ID == "" {
		return "", errors.New("workspace ID missing in response")
	}
	return payload.Data.ID, nil
}

func setTFCHeaders(req *http.Request, token string) {
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/vnd.api+json")
}

func fatal(err error) {
	fmt.Fprintf(os.Stderr, "Error: %v\n", err)
	os.Exit(1)
}
