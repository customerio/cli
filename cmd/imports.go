package cmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

	"github.com/customerio/cli/internal/output"
	"github.com/customerio/cli/internal/validate"
	"github.com/spf13/cobra"
)

var importsCmd = &cobra.Command{
	Use:   "imports",
	Short: "Upload files for imports",
	Long: `Upload a CSV file for an import.

Creating, validating and starting the import go through 'cio api'.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		return cmd.Help()
	},
}

var importsUploadCmd = &cobra.Command{
	Use:   "upload",
	Short: "Upload a CSV file to import",
	Long: `Upload a CSV file to Customer.io's import storage and print the path that
creates an import from it.

The command asks Customer.io for a signed upload, then sends the file straight
to the storage bucket that signature names. It prints {"path": "..."}; pass that
path as import.path when you create the import with 'cio api'.

Endpoint: POST /v1/environments/{environment_id}/imports/sign

Examples:
  cio imports upload --environment-id 123 --file @people.csv

  cio imports upload --environment-id 123 --file @people.csv --jq .path -r`,
	Args: cobra.NoArgs,
	RunE: runImportsUpload,
}

func init() {
	importsUploadCmd.Flags().String("environment-id", "", "Workspace/environment ID (default: CIO_ENVIRONMENT_ID)")
	importsUploadCmd.Flags().String("file", "", "CSV file to upload: --file @path (file=@path also works)")
	importsCmd.AddCommand(importsUploadCmd)
	rootCmd.AddCommand(importsCmd)
}

// importSignType is the only file type this command uploads.
const importSignType = "text/csv"

func runImportsUpload(cmd *cobra.Command, args []string) error {
	envID, _ := cmd.Flags().GetString("environment-id")
	if envID == "" {
		envID = os.Getenv("CIO_ENVIRONMENT_ID")
	}
	if envID == "" {
		err := fmt.Errorf("--environment-id is required (or set CIO_ENVIRONMENT_ID)")
		output.PrintError(output.CodeValidationError, err.Error(), map[string]any{"flag": "--environment-id"})
		return err
	}
	if err := validate.ValidateResourceID(envID); err != nil {
		output.PrintError(output.CodeValidationError, fmt.Sprintf("invalid environment-id: %s", err.Error()), map[string]any{"flag": "--environment-id"})
		return err
	}

	filename, content, err := readImportFile(cmd)
	if err != nil {
		output.PrintError(output.CodeValidationError, err.Error(), map[string]any{"flag": "--file"})
		return err
	}

	c := clientFromCmd(cmd)
	if c == nil {
		return errNoClient(cmd)
	}

	signPath := fmt.Sprintf("/v1/environments/%s/imports/sign", envID)
	signBody, err := json.Marshal(map[string]string{
		"name": filename,
		"size": strconv.Itoa(len(content)),
		"type": importSignType,
	})
	if err != nil {
		return err
	}

	if GetDryRun(cmd) {
		return output.FprintJSON(cmd.OutOrStdout(), map[string]any{
			"dry_run": true,
			"method":  http.MethodPost,
			"url":     c.BaseURL() + signPath,
			"body":    json.RawMessage(signBody),
		})
	}

	signed, err := c.Do(cmd.Context(), http.MethodPost, signPath, nil, signBody)
	if err != nil {
		return handleAPIError(err)
	}

	target, err := parseSignedUpload(signed)
	if err != nil {
		output.PrintError(output.CodeAPIError, err.Error(), nil)
		return err
	}

	timeout, _ := cmd.Flags().GetDuration("timeout")
	path, err := target.upload(cmd.Context(), filename, content, timeout)
	if err != nil {
		var details map[string]any
		if ue, ok := err.(*bucketUploadError); ok {
			details = map[string]any{"provider": target.provider}
			if ue.status != 0 {
				details["status_code"] = ue.status
			}
		}
		output.PrintError(output.CodeAPIError, err.Error(), details)
		return err
	}

	result, err := json.Marshal(map[string]string{"path": path})
	if err != nil {
		return err
	}
	return printWriteResult(cmd, http.MethodPost, result, GetJQFlag(cmd))
}

// readImportFile reads --file @path (or a bare path) under the CLI's upload
// size limit.
func readImportFile(cmd *cobra.Command) (string, []byte, error) {
	binding, _ := cmd.Flags().GetString("file")
	if binding == "" {
		return "", nil, fmt.Errorf("--file is required: --file @path")
	}
	field, path, err := splitFileBinding(binding)
	if err != nil {
		return "", nil, err
	}
	if field != defaultFilePartField {
		return "", nil, fmt.Errorf("--file %s: takes only a path, as --file @path", binding)
	}
	// Stat before opening: opening a FIFO with no writer blocks with no deadline.
	info, err := os.Stat(path)
	if err != nil {
		return "", nil, fmt.Errorf("--file %s: %w", binding, err)
	}
	if !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("--file %s: is not a regular file", binding)
	}
	content, err := readUploadFile(path)
	if err != nil {
		return "", nil, fmt.Errorf("--file %s: %w", binding, err)
	}
	name := filepath.Base(path)
	if err := validate.ValidateStringValue("file name", name); err != nil {
		return "", nil, err
	}
	return name, content, nil
}
