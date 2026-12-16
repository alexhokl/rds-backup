package client

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/viper"
)

// NativeRestoreParameters contains restore information
type NativeRestoreParameters struct {
	BaseRestoreParameters
	CustomDataPath string
	ServerPath     string
}

// DefaultServerInstallationPath path to the native SQL server installation
const DefaultServerInstallationPath = "C:\\Program Files\\Microsoft SQL Server\\MSSQL13.MSSQLSERVER\\MSSQL\\"

// NativeClient is a SQL client runs sqlcmd on a machine
type NativeClient struct{}

// IsEnvironmentSatisfied returns if this client can be run on this machine
func (c *NativeClient) IsEnvironmentSatisfied() bool {
	args := []string{"-?"}
	_, err := executeSQLCmd(args)
	return err == nil
}

// GetStatus returns the status of the latest backup
func (c *NativeClient) GetStatus(params *DatabaseParameters, taskID string) (string, error) {
	query := "SELECT TOP 1 lifecycle FROM @s"
	if taskID != "" {
		query = fmt.Sprintf("SELECT lifecycle FROM @s WHERE task_id = %s", taskID)
	}

	statement := fmt.Sprintf(`SET NOCOUNT ON

	%s

	INSERT INTO @s
	exec msdb.dbo.rds_task_status @db_name='%s'

	%s

	SET NOCOUNT OFF`, statusTableDeclaration, params.DatabaseName, query)

	args := getSQLCommandArgs(params, statement)
	output, err := executeSQLCmd(args)
	if err != nil {
		return "", err
	}
	return getSQLOutput(output), nil
}

// GetCompletionPercentage returns the percentage of completion of the latest backup
func (c *NativeClient) GetCompletionPercentage(params *DatabaseParameters) (string, error) {
	statement := fmt.Sprintf(`SET NOCOUNT ON

	%s

	INSERT INTO @s
	exec msdb.dbo.rds_task_status @db_name='%s'

	SELECT TOP 1 complete FROM @s

	SET NOCOUNT OFF`, statusTableDeclaration, params.DatabaseName)

	args := getSQLCommandArgs(params, statement)
	output, err := executeSQLCmd(args)
	if err != nil {
		return "", err
	}
	return getSQLOutput(output), nil
}

// GetTaskMessage returns the message of the latest backup task
func (c *NativeClient) GetTaskMessage(params *DatabaseParameters) (string, error) {
	statement := fmt.Sprintf(`SET NOCOUNT ON

	%s

	INSERT INTO @s
	exec msdb.dbo.rds_task_status @db_name='%s'

	SELECT TOP 1 task_info FROM @s

	SET NOCOUNT OFF`, statusTableDeclaration, params.DatabaseName)

	args := getSQLCommandArgs(params, statement)
	output, err := executeSQLCmd(args)
	if err != nil {
		return "", err
	}
	return getSQLOutput(output), nil
}

// StartBackup creates a new backup
func (c *NativeClient) StartBackup(params *BackupParameters) (string, error) {
	statement := fmt.Sprintf(`SET NOCOUNT ON

		%s

		INSERT INTO @s
		exec msdb.dbo.rds_backup_database
			@source_db_name='%s',
			@s3_arn_to_backup_to='arn:aws:s3:::%s/%s',
			@overwrite_S3_backup_file=1;

		SELECT TOP 1 task_id FROM @s

		SET NOCOUNT OFF`,
		createTableDeclaration,
		params.DatabaseName,
		params.BucketName,
		params.Filename)

	args := getSQLCommandArgs(&params.DatabaseParameters, statement)
	output, err := executeSQLCmd(args)
	if err != nil {
		return "", err
	}
	lines := strings.Split(output, "\n")
	if len(lines) < 4 {
		return "", errors.New(output)
	}
	return strings.TrimSpace(lines[3]), nil
}

// GetLogicalNames returns the logical names of MDF and LDF
func (c *NativeClient) GetLogicalNames(params *DatabaseParameters) (string, string, error) {
	dataNameQuery := "SELECT name FROM sys.master_files WHERE database_id = db_id() AND type = 0"
	logNameQuery := "SELECT name FROM sys.master_files WHERE database_id = db_id() AND type = 1"

	outputData, errData := executeSQLCmd(getSQLCommandArgs(params, dataNameQuery))
	if errData != nil {
		return "", "", errData
	}
	dataName := getSQLOutput(outputData)

	outputLog, errLog := executeSQLCmd(getSQLCommandArgs(params, logNameQuery))
	if errLog != nil {
		return "", "", errLog
	}
	logName := getSQLOutput(outputLog)

	return dataName, logName, nil
}

// RestoreNative restores a backup onto a local instance of SQL server
func RestoreNative(params *NativeRestoreParameters) error {
	pathToBak := getPathToBak(&params.BaseRestoreParameters)
	_, errFile := os.Stat(pathToBak)
	if errFile != nil {
		return errFile
	}

	serverDirectory := params.ServerPath
	serverBackupDirectory := filepath.Join(serverDirectory, "Backup\\")
	serverMdfDirectory := filepath.Join(serverDirectory, "DATA\\")
	serverLdfDirectory := filepath.Join(serverDirectory, "LOG\\")

	pathToBackup := filepath.Join(serverBackupDirectory, params.Filename)

	fmt.Println("Starting to restore onto local SQL Server...")

	if err := copyFile(pathToBak, pathToBackup); err != nil {
		return fmt.Errorf("unable to copy %s to %s: %w", pathToBak, pathToBackup, err)
	}

	fmt.Printf("Copied from %s to %s to prepare restoration.\n", pathToBak, pathToBackup)

	mdfDirectory := serverMdfDirectory
	ldfDirectory := serverLdfDirectory

	if params.CustomDataPath != "" {
		if _, errCustomPath := os.Stat(params.CustomDataPath); os.IsNotExist(errCustomPath) {
			return errCustomPath
		}
		mdfDirectory = params.CustomDataPath
		ldfDirectory = params.CustomDataPath
	}

	mdfPath := filepath.Join(mdfDirectory, fmt.Sprintf("%s.mdf", params.DatabaseName))
	ldfPath := filepath.Join(ldfDirectory, fmt.Sprintf("%s.ldf", params.DatabaseName))

	fmt.Println("Restoring...")

	restoreArgs := []string{
		"-Q",
		fmt.Sprintf("RESTORE DATABASE %s FROM DISK=N'%s' WITH FILE=1, NOUNLOAD, REPLACE, STATS=5, MOVE '%s' TO '%s', MOVE '%s' TO '%s'", params.DatabaseName, pathToBackup, params.DataName, mdfPath, params.LogName, ldfPath),
	}

	_, err := executeSQLCmd(restoreArgs)
	if err != nil {
		return err
	}
	fmt.Printf("Restore has been completed (as database '%s').\n", params.DatabaseName)

	errRemove := os.Remove(pathToBackup)
	if errRemove != nil {
		return errRemove
	}
	fmt.Printf("Removed file %s. Clean up done.\n", pathToBackup)

	return nil
}

func executeSQLCmd(args []string) (string, error) {
	if viper.GetBool("verbose") {
		fmt.Println("Command executed:", "sqlcmd", args)
	}
	byteOutput, err := exec.Command("sqlcmd", args...).Output() // #nosec G204 -- fixed binary; args come from this tool's own options and config, no shell
	return string(byteOutput), err
}

func getSQLCommandArgs(params *DatabaseParameters, statement string) []string {
	return []string{
		"-S",
		params.Server,
		"-d",
		params.DatabaseName,
		"-U",
		params.Username,
		"-P",
		params.Password,
		"-Q",
		statement,
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(filepath.Clean(src))
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := os.Create(filepath.Clean(dst))
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()

	_, err = io.Copy(out, in)
	if err != nil {
		return err
	}
	return out.Close()
}
