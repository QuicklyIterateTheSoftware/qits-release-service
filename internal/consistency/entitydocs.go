package consistency

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"
	"syscall"

	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-release-service/internal/tool"
)

const (
	defaultEntitiesPath = "docs/entities.json"
	defaultDatabaseDir  = "docs/database/"
	entitiesGuidance    = "generate it with entitydocs.CheckExposure in TestEntityExposure"
	databaseGuidance    = "generate it with entitydocs.CheckDiagrams in TestEntityDiagram"
)

// migrationFileRule matches SQL migration files (V<digits>__<name>.sql),
// aligned with platform/migration-versions.sh.
var migrationFileRule = regexp.MustCompile(`^V[0-9]+__.*\.sql$`)

// skipMigrationDirs are directories skipped when scanning for SQL migrations.
var skipMigrationDirs = map[string]bool{
	".git":         true,
	"vendor":       true,
	"testdata":     true,
	"node_modules": true,
	"target":       true,
}

// entityDocsOf runs EntityDocsRefusals on the worktree and joins any refusals
// with "; ". checked reports whether the rule applied to this fold.
func entityDocsOf(root *os.Root, release, deployments []byte) (bool, string, error) {
	checked, refusals, err := EntityDocsRefusals(root, release, deployments)
	if err != nil {
		return false, "", err
	}
	return checked, strings.Join(refusals, "; "), nil
}

// EntityDocsRefusals checks that a Go service with SQL migrations declares and
// commits its entity exposure report (contracts.entities) and database diagram
// directory (contracts.database) (qits-6208).
//
// The check applies only when ALL of the following hold:
//   - root contains a regular go.mod file;
//   - release.yml declares `archetype: go-service` OR deployments.yml exists;
//   - at least one SQL migration matching ^V[0-9]+__.*\.sql$ exists in a
//     migrations/ directory (skipping .git, vendor, testdata, node_modules,
//     target, and nested Go modules).
//
// Go libraries with shared migrations (such as qits-eventstream-golib, which
// uses archetype: go-library and has no deployments.yml), migration-less Go
// services, and non-Go services are skipped.
func EntityDocsRefusals(root *os.Root, release, deployments []byte) (bool, []string, error) {
	hasGoMod, err := hasRegularFile(root, "go.mod")
	if err != nil {
		return false, nil, err
	}
	if !hasGoMod {
		return false, nil, nil
	}

	var rel map[string]any
	if err := yaml.Unmarshal(release, &rel); err != nil {
		return false, nil, fmt.Errorf("%s does not parse: %v", ReleasePath, err)
	}
	archetype := ""
	if s, ok := rel["archetype"].(string); ok {
		archetype = strings.TrimSpace(s)
	}
	if archetype != "go-service" && deployments == nil {
		return false, nil, nil
	}

	hasMigrations, err := hasSQLMigrations(root)
	if err != nil {
		return false, nil, err
	}
	if !hasMigrations {
		return false, nil, nil
	}

	var contracts map[string]any
	if rawContracts, ok := rel["contracts"]; ok && rawContracts != nil {
		if m, ok := rawContracts.(map[string]any); ok {
			contracts = m
		}
	}

	var refusals []string

	// Validate contracts.entities and the entity exposure JSON report.
	entRefusals, err := validateEntitiesReport(root, contracts)
	if err != nil {
		return true, nil, err
	}
	refusals = append(refusals, entRefusals...)

	// Validate contracts.database and the database diagram markdown directory.
	dbRefusals, err := validateDatabaseReport(root, contracts)
	if err != nil {
		return true, nil, err
	}
	refusals = append(refusals, dbRefusals...)

	return true, refusals, nil
}

func validateEntitiesReport(root *os.Root, contracts map[string]any) ([]string, error) {
	raw, present := contracts["entities"]
	if !present || raw == nil {
		return missingEntitiesSetting(root)
	}
	str, ok := raw.(string)
	if !ok {
		return []string{fmt.Sprintf("%s has invalid contracts.entities (must be a clean repo-relative file path, e.g. contracts.entities: %s; %s)", ReleasePath, defaultEntitiesPath, entitiesGuidance)}, nil
	}
	p := strings.TrimSpace(str)
	if p == "" {
		return missingEntitiesSetting(root)
	}
	if !isCleanRepoFilePath(p) {
		return []string{fmt.Sprintf("%s has invalid contracts.entities %q (must be a clean repo-relative file path, e.g. %s; %s)", ReleasePath, p, defaultEntitiesPath, entitiesGuidance)}, nil
	}
	msg, err := checkEntitiesFile(root, p, true)
	if err != nil {
		return nil, err
	}
	if msg != "" {
		return []string{msg}, nil
	}
	return nil, nil
}

func missingEntitiesSetting(root *os.Root) ([]string, error) {
	refusals := []string{
		fmt.Sprintf("%s is missing contracts.entities (e.g. contracts.entities: %s; %s)", ReleasePath, defaultEntitiesPath, entitiesGuidance),
	}
	msg, err := checkEntitiesFile(root, defaultEntitiesPath, false)
	if err != nil {
		return nil, err
	}
	if msg != "" {
		refusals = append(refusals, msg)
	}
	return refusals, nil
}

func checkEntitiesFile(root *os.Root, p string, declared bool) (string, error) {
	subject := p
	if declared {
		subject = fmt.Sprintf("%s (declared by contracts.entities in %s)", p, ReleasePath)
	}
	info, err := root.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Sprintf("%s is missing; %s", subject, entitiesGuidance), nil
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return fmt.Sprintf("%s is not a regular file; %s", subject, entitiesGuidance), nil
	}
	raw, err := tool.ReadFile(root, p, maxFile)
	if err != nil {
		return "", err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return fmt.Sprintf("%s is empty; %s", subject, entitiesGuidance), nil
	}
	if !json.Valid(raw) {
		return fmt.Sprintf("%s is not valid JSON; %s", subject, entitiesGuidance), nil
	}
	return "", nil
}

func validateDatabaseReport(root *os.Root, contracts map[string]any) ([]string, error) {
	raw, present := contracts["database"]
	if !present || raw == nil {
		return missingDatabaseSetting(root)
	}
	str, ok := raw.(string)
	if !ok {
		return []string{fmt.Sprintf("%s has invalid contracts.database (must be a clean repo-relative directory path, e.g. contracts.database: %s; %s)", ReleasePath, defaultDatabaseDir, databaseGuidance)}, nil
	}
	p := strings.TrimSpace(str)
	if p == "" {
		return missingDatabaseSetting(root)
	}
	cleanDir, ok := cleanRepoDirPath(p)
	if !ok {
		return []string{fmt.Sprintf("%s has invalid contracts.database %q (must be a clean repo-relative directory path, e.g. %s; %s)", ReleasePath, p, defaultDatabaseDir, databaseGuidance)}, nil
	}
	msg, err := checkDatabaseDir(root, cleanDir, p, true)
	if err != nil {
		return nil, err
	}
	if msg != "" {
		return []string{msg}, nil
	}
	return nil, nil
}

func missingDatabaseSetting(root *os.Root) ([]string, error) {
	refusals := []string{
		fmt.Sprintf("%s is missing contracts.database (e.g. contracts.database: %s; %s)", ReleasePath, defaultDatabaseDir, databaseGuidance),
	}
	msg, err := checkDatabaseDir(root, strings.TrimSuffix(defaultDatabaseDir, "/"), defaultDatabaseDir, false)
	if err != nil {
		return nil, err
	}
	if msg != "" {
		refusals = append(refusals, msg)
	}
	return refusals, nil
}

func checkDatabaseDir(root *os.Root, cleanDir, displayPath string, declared bool) (string, error) {
	subject := displayPath
	if declared {
		subject = fmt.Sprintf("%s (declared by contracts.database in %s)", displayPath, ReleasePath)
	}
	d, err := tool.OpenDir(root, cleanDir)
	if errors.Is(err, fs.ErrNotExist) {
		if !declared {
			return fmt.Sprintf("%s (%s*.md) is missing; %s", displayPath, displayPath, databaseGuidance), nil
		}
		return fmt.Sprintf("%s is missing; %s", subject, databaseGuidance), nil
	}
	if errors.Is(err, syscall.ENOTDIR) {
		return fmt.Sprintf("%s is not a directory; %s", subject, databaseGuidance), nil
	}
	if err != nil {
		return "", err
	}
	entries, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		if e.Type().IsRegular() {
			return "", nil
		}
		if e.Type()&fs.ModeSymlink != 0 {
			ok, err := hasRegularFile(root, cleanDir+"/"+e.Name())
			if err != nil {
				return "", err
			}
			if ok {
				return "", nil
			}
		}
	}
	return fmt.Sprintf("%s has no .md diagram files; %s", subject, databaseGuidance), nil
}

func isCleanRepoFilePath(p string) bool {
	if p == "" || p == "." || strings.Contains(p, "\\") {
		return false
	}
	return fs.ValidPath(p) && path.Clean(p) == p
}

func cleanRepoDirPath(p string) (string, bool) {
	if p == "" || strings.Contains(p, "\\") {
		return "", false
	}
	trimmed := strings.TrimSuffix(p, "/")
	if trimmed == "" || trimmed == "." {
		return "", false
	}
	if !fs.ValidPath(trimmed) || path.Clean(trimmed) != trimmed {
		return "", false
	}
	return trimmed, true
}

func hasRegularFile(root *os.Root, p string) (bool, error) {
	f, err := tool.Open(root, p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_ = f.Close()
	return true, nil
}

// hasSQLMigrations reports whether root contains at least one SQL migration
// file (V<digits>__*.sql) directly inside a migrations/ directory, skipping
// .git, vendor, testdata, node_modules, target, and nested Go modules.
func hasSQLMigrations(root *os.Root) (bool, error) {
	found, err := dirHasSQLMigrations(root, "migrations")
	if err != nil || found {
		return found, err
	}
	return walkSQLMigrations(root, ".")
}

func dirHasSQLMigrations(root *os.Root, dir string) (bool, error) {
	d, err := tool.OpenDir(root, dir)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	entries, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return false, err
	}
	return entriesHaveSQLMigration(root, dir, entries)
}

func walkSQLMigrations(root *os.Root, dir string) (bool, error) {
	d, err := tool.OpenDir(root, dir)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	entries, err := d.ReadDir(-1)
	_ = d.Close()
	if err != nil {
		return false, err
	}
	if dir != "." {
		for _, e := range entries {
			if e.Name() == "go.mod" && !e.IsDir() {
				// Nested Go module: do not treat its migrations as this service's.
				return false, nil
			}
		}
		if dir == "migrations" || strings.HasSuffix(dir, "/migrations") {
			found, err := entriesHaveSQLMigration(root, dir, entries)
			if err != nil || found {
				return found, err
			}
		}
	}
	for _, e := range entries {
		if !e.IsDir() || skipMigrationDirs[e.Name()] {
			continue
		}
		child := e.Name()
		if dir != "." {
			child = dir + "/" + e.Name()
		}
		found, err := walkSQLMigrations(root, child)
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}

func entriesHaveSQLMigration(root *os.Root, dir string, entries []fs.DirEntry) (bool, error) {
	for _, e := range entries {
		if !migrationFileRule.MatchString(e.Name()) {
			continue
		}
		if e.Type().IsRegular() {
			return true, nil
		}
		if e.Type()&fs.ModeSymlink != 0 {
			ok, err := hasRegularFile(root, dir+"/"+e.Name())
			if err != nil {
				return false, err
			}
			if ok {
				return true, nil
			}
		}
	}
	return false, nil
}
