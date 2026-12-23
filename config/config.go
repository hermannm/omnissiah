package config

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/goccy/go-yaml"
	"hermannm.dev/errclose"
	"hermannm.dev/wrap"

	"hermannm.dev/omnissiah/internal/iterutil"
)

type Config struct {
	DefaultModel *Model `yaml:"defaultModel,omitempty"`
	// sbx kits to apply to all Omnissiah prayers:
	// https://docs.docker.com/ai/sandboxes/customize/use-kits/
	DefaultKits     []Kit     `yaml:"defaultKits,omitempty"`
	AllowedNetworks []Network `yaml:"allowedNetworks,omitempty"`
	Projects        []Project `yaml:"projects"`
	// Omitted from YAML, since we set this ourselves.
	//exhaustruct:optional
	Path Path `yaml:"-"`
	// We include the user's home directory in the config struct after parsing, so that we don't
	// have to call [os.UserHomeDir] again later.
	//exhaustruct:optional
	Homedir string `yaml:"-"`
}

type Project struct {
	Name string `yaml:"name"`
	Path string `yaml:"path"`
	// Populated in [Load].
	//exhaustruct:optional
	AbsolutePath string `yaml:"-"`
	Model        *Model `yaml:"model,omitempty"`
	// sbx kits to apply to Omnissiah prayers in this project
	Kits      []Kit     `yaml:"kits,omitempty"`
	Bootstrap []Command `yaml:"bootstrap,omitempty"`
	Startup   []Command `yaml:"startup,omitempty"`
}

func (project Project) TemplateName() string {
	// Use omnissiah prefix to avoid conflicts
	return "omnissiah-" + project.Name
}

// sbx saves local templates with a "docker.io/library/" prefix, and a "latest" tag by default.
func (project Project) FullTemplateTag() string {
	return "docker.io/library/" + project.TemplateName() + ":latest"
}

type Model struct {
	Name ModelName `yaml:"name"`
	// Args to the model.
	Args []string `yaml:"args,omitempty"`
	// Args for the sbx kit that the model is built on.
	KitArgs []string `yaml:"kitArgs,omitempty"`
}

// See [Kit.ShortName] (models are kits in sbx).
func (model Model) ShortKitName() string {
	return getShortKitName(string(model.Name))
}

type Network struct {
	Host    string   `yaml:"host"`
	Methods []string `yaml:"methods,omitempty"`
}

type Kit struct {
	// From sbx docs: "directory, ZIP, git, or OCI"
	Path string `yaml:"path"`
	// Set with [setAbsoluteKitPaths].
	//exhaustruct:optional
	AbsolutePath string `yaml:"-"`
	// Arguments to pass to the kit (Docker build args).
	Args []string `yaml:"args,omitempty"`
	// Host directories to mount into the sandbox, if the kit declares a host-mount capability.
	// https://docs.docker.com/ai/sandboxes/customize/use-kits/#choose-directories-for-kit-host-mounts
	Mounts []Mount `yaml:"mounts,omitempty"`
}

// ShortName returns the sbx "name" of the kit, which is the last path component of the kit's path.
// Used to set kit args for specific kits.
//
// Not really well documented, but hinted at here: "A workload's agent name comes from the last
// component of its repository name"
// https://docs.docker.com/ai/sandboxes/customize/use-kits/#published-v3-workloads
func (kit Kit) ShortName() string {
	return getShortKitName(kit.AbsolutePath)
}

// See [Kit.ShortName].
func getShortKitName(fullName string) string {
	// First remove string after ":", which is the version
	name, _, _ := strings.CutLast(fullName, ":")
	// Then split the last path component
	_, name = filepath.Split(name)
	return name
}

// Represented as a string in YAML, on the format <host-path>:<sandbox-path>.
type Mount struct {
	// <host-path>:<sandbox-path>
	FullPath string
	// Populated by [Mount.setAbsolutePaths].
	FullPathAbsolute string
	HostPath         string
	// Populated by [Mount.setAbsolutePaths].
	HostPathAbsolute string
	SandboxPath      string
	// Populated by [Mount.setAbsolutePaths].
	SandboxPathAbsolute string
}

const mountSeparator = ":"

func (mount *Mount) UnmarshalYAML(data []byte) error {
	if err := yaml.Unmarshal(data, &mount.FullPath); err != nil {
		return err
	}

	split := strings.Split(mount.FullPath, mountSeparator)
	if len(split) != 2 {
		return fmt.Errorf(
			"mount path must be on format '<host-path>:<sandbox-path>', got '%s'",
			mount.FullPath,
		)
	}
	mount.HostPath = split[0]
	mount.SandboxPath = split[1]
	return nil
}

func (mount *Mount) setAbsolutePaths(homedir string) {
	mount.HostPathAbsolute = ExpandHomedir(mount.HostPath, homedir)
	mount.SandboxPathAbsolute = ExpandHomedir(mount.SandboxPath, agentHomedir)
	mount.FullPathAbsolute = mount.HostPathAbsolute + mountSeparator + mount.SandboxPathAbsolute
}

// Command either has a non-blank Cmd, or a non-nil Copy, never both.
type Command struct {
	Cmd string
	// Cmd with ~ expanded to /home/agent.
	CmdAbsolute string

	Copy *CopyCommand
}

func (cmd *Command) UnmarshalText(text []byte) error {
	cmdStr := string(text)
	if cmdStr == "" {
		return errors.New("bootstrap command string cannot be empty")
	}

	switch {
	case strings.HasPrefix(cmdStr, copyFromHostString):
		copyCmd, err := parseCopyCommand(cmdStr, copyFromHostString, toSandboxString, false)
		if err != nil {
			return wrap.ErrorWithAttrs(err, "invalid COPY command", "command", cmdStr)
		}
		cmd.Copy = &copyCmd
	case strings.HasPrefix(cmdStr, copyFromSandboxString):
		copyCmd, err := parseCopyCommand(cmdStr, copyFromSandboxString, toHostString, true)
		if err != nil {
			return wrap.ErrorWithAttrs(err, "invalid COPY command", "command", cmdStr)
		}
		cmd.Copy = &copyCmd
	default:
		cmd.Cmd = cmdStr
	}

	return nil
}

type CopyCommand struct {
	From CopyTarget
	To   CopyTarget
}

type CopyTarget struct {
	Path      string
	IsSandbox bool
	//exhaustruct:optional
	AbsolutePath string
}

const (
	copyFromHostString    = "COPY FROM HOST "
	copyFromSandboxString = "COPY FROM SANDBOX "
	toHostString          = " TO HOST "
	toSandboxString       = " TO SANDBOX "
)

func parseCopyCommand(
	cmdStr string,
	fromString string,
	toString string,
	fromSandbox bool,
) (CopyCommand, error) {
	withoutFrom, hadFrom := strings.CutPrefix(cmdStr, fromString)
	if !hadFrom {
		return CopyCommand{}, fmt.Errorf("COPY command must start with '%s'", fromString)
	}

	split := strings.SplitN(withoutFrom, toString, 2)
	if len(split) != 2 {
		return CopyCommand{}, fmt.Errorf("COPY command must include '%s'", toString)
	}
	fromPath, toPath := split[0], split[1]

	if fromPath == "" || toPath == "" {
		return CopyCommand{}, errors.New("paths in COPY command cannot be blank")
	}

	return CopyCommand{
		From: CopyTarget{Path: fromPath, IsSandbox: fromSandbox},
		To:   CopyTarget{Path: toPath, IsSandbox: !fromSandbox},
	}, nil
}

func (cp CopyCommand) String() string {
	if cp.From.IsSandbox {
		return copyFromSandboxString + cp.From.AbsolutePath + toHostString + cp.To.Path
	} else {
		return copyFromHostString + cp.From.Path + toSandboxString + cp.To.AbsolutePath
	}
}

// The home directory for agents in Docker sandboxes:
// https://docs.docker.com/ai/sandboxes/customize/author/build-an-agent/#create-the-agent-account
const agentHomedir = "/home/agent"

func (c *CopyTarget) setAbsolutePath(userHomeDir string, projectAbsolutePath string) {
	c.AbsolutePath = c.Path
	if c.IsSandbox {
		c.AbsolutePath = ExpandHomedir(c.AbsolutePath, agentHomedir)
		c.AbsolutePath = ExpandRelativeDir(c.AbsolutePath, projectAbsolutePath)
	} else {
		c.AbsolutePath = ExpandHomedir(c.AbsolutePath, userHomeDir)
		c.AbsolutePath = ExpandRelativeDir(c.AbsolutePath, projectAbsolutePath)
	}
}

func setCommandAbsolutePaths(commands []Command, homedir string, projectAbsolutePath string) {
	for cmd := range iterutil.Mutable(commands) {
		if cmd.Copy != nil {
			cmd.Copy.From.setAbsolutePath(homedir, projectAbsolutePath)
			cmd.Copy.To.setAbsolutePath(homedir, projectAbsolutePath)
		}
		if cmd.Cmd != "" {
			cmd.CmdAbsolute = ExpandHomedir(cmd.Cmd, agentHomedir)
		}
	}
}

func Load() (cfg Config, returnErr error) {
	homedir, err := os.UserHomeDir()
	if err != nil {
		return Config{}, wrap.Error(err, "could not get user home dir")
	}
	configPath, configHome := getConfigPath(homedir)

	configFile, err := os.Open(configPath.Absolute)
	if err != nil {
		return Config{}, wrap.ErrorWithAttrs(
			err,
			"failed to open config file",
			"path", configPath.Short,
		)
	}
	defer errclose.Closef(configFile, &returnErr, "config file %s", configPath.Short)

	if err := yaml.NewDecoder(configFile).Decode(&cfg); err != nil {
		return Config{}, wrap.ErrorWithAttrs(
			err,
			"failed to parse config file as YAML",
			"path", configPath.Short,
		)
	}
	cfg.Path = configPath
	cfg.Homedir = homedir
	setAbsoluteKitPaths(cfg.DefaultKits, homedir, configHome)

	for project := range iterutil.Mutable(cfg.Projects) {
		if project.Model == nil && cfg.DefaultModel == nil {
			return Config{}, wrap.ErrorWithAttrs(
				err,
				"either 'defaultModel' or 'project.model' must be set in config",
				"path", configPath.Short,
			)
		}

		setAbsoluteKitPaths(project.Kits, homedir, configHome)
		project.populateDefaults(cfg)
		project.AbsolutePath = ExpandHomedir(project.Path, homedir)

		setCommandAbsolutePaths(project.Bootstrap, homedir, project.AbsolutePath)
		setCommandAbsolutePaths(project.Startup, homedir, project.AbsolutePath)
	}

	return cfg, nil
}

func (cfg Config) GetProject(projectName string) (Project, error) {
	project, ok := iterutil.Find(
		cfg.Projects,
		func(project Project) bool {
			return project.Name == projectName
		},
	)
	if !ok {
		return Project{}, fmt.Errorf("no project configured with name '%s'", projectName)
	}

	return project, nil
}

func (cfg Config) GetCurrentProject() (Project, error) {
	path, err := os.Getwd()
	if err != nil {
		return Project{}, wrap.Error(err, "failed to get current directory to determine project")
	}

	project, ok := iterutil.Find(
		cfg.Projects,
		func(p Project) bool {
			return strings.HasPrefix(path, p.AbsolutePath)
		},
	)
	if !ok {
		return Project{}, fmt.Errorf(
			"'%s' is not a configured project path in %s",
			CollapseHomedir(path, cfg.Homedir), cfg.Path.Short,
		)
	}

	return project, nil
}

func (project *Project) populateDefaults(cfg Config) {
	if project.Model == nil {
		project.Model = cfg.DefaultModel
	}

	// Merge project-specific kits with default kits
	project.Kits = slices.Concat(cfg.DefaultKits, project.Kits)
}

// Populates [Kit.AbsolutePath] by:
//   - Expanding `~` to the user's homedir
//   - Expanding `./` to the Omnissiah config home (`~/.config/omnissiah`)
func setAbsoluteKitPaths(kits []Kit, homedir string, configHome Path) {
	for kit := range iterutil.Mutable(kits) {
		kit.AbsolutePath = ExpandHomedir(kit.Path, homedir)

		split := splitPath(kit.Path)
		if len(split) != 0 && split[0] == "." {
			split[0] = configHome.Absolute
			kit.AbsolutePath = filepath.Join(split...)
		}

		for mount := range iterutil.Mutable(kit.Mounts) {
			mount.setAbsolutePaths(homedir)
		}
	}
}

func Initialize() (returnErr error) {
	homedir, err := os.UserHomeDir()
	if err != nil {
		return wrap.Error(err, "could not get user home dir")
	}
	configPath, _ := getConfigPath(homedir)

	if fileExists(configPath.Absolute) {
		slog.Info(fmt.Sprintf("%s already exists, skipping initialization", configPath.Short))
		return nil
	}

	configDir, _ := filepath.Split(configPath.Absolute)
	if err := os.MkdirAll(configDir, configDirPermissions); err != nil {
		return wrap.ErrorWithAttrs(
			err,
			"failed to create directory for Omnissiah config",
			"path", configPath.Short,
		)
	}

	configFile, err := os.Create(configPath.Absolute)
	if err != nil {
		return wrap.ErrorWithAttrs(
			err,
			"failed to create Omnissiah config file",
			"path", configPath.Short,
		)
	}
	defer errclose.Closef(configFile, &returnErr, "config file %s", configPath.Short)

	encoder := yaml.NewEncoder(configFile, yaml.IndentSequence(true))
	defer errclose.Close(encoder, &returnErr, "YAML encoder")

	startingConfig := Config{
		DefaultModel: new(
			Model{
				Name:    "claude",
				Args:    nil,
				KitArgs: []string{"model=opus"},
			},
		),
		DefaultKits: nil,
		AllowedNetworks: []Network{
			{Host: "registry.npmjs.org", Methods: []string{"GET"}},
		},
		Projects: []Project{{
			Name:      "example",
			Path:      filepath.Join("~", "example"),
			Model:     nil,
			Kits:      nil,
			Bootstrap: nil,
			Startup:   nil,
		}},
	}

	if err := encoder.Encode(startingConfig); err != nil {
		return wrap.Error(err, "failed to encode config YAML")
	}

	slog.Info("Initialized Omnissiah config", "path", configPath.Short, "config", startingConfig)
	return nil
}

// File permissions used by most under directories under `~/.config`.
const configDirPermissions = 0755

type Path struct {
	Absolute string
	Short    string
}

func getConfigPath(homedir string) (configPath Path, configHome Path) {
	// Honor XDG_CONFIG_HOME env variable for config file directory
	// https://specifications.freedesktop.org/basedir/latest/
	userConfigHome := os.Getenv("XDG_CONFIG_HOME")
	if userConfigHome == "" {
		// Default to ~/.config
		userConfigHome = filepath.Join("~", ".config")
	} else {
		// If XDG_CONFIG_HOME is set, collapse home dir in path to ~, so we can return both variants
		// below
		userConfigHome = CollapseHomedir(userConfigHome, homedir)
	}

	configHomeShort := filepath.Join(userConfigHome, "omnissiah")
	configHome = Path{Short: configHomeShort, Absolute: ExpandHomedir(configHomeShort, homedir)}

	configPathShort := filepath.Join(configHomeShort, "config.yml")
	configPath = Path{Short: configPathShort, Absolute: ExpandHomedir(configPathShort, homedir)}

	return configPath, configHome
}

type ModelName string

// Known values for [Model.Name]. This list is not exhaustive, so [Model.Name] may have values
// outside
// of this list.
//
// See "Available agents" at https://docs.docker.com/reference/cli/sbx/run/
const (
	ModelClaude      ModelName = "claude"
	ModelCodex       ModelName = "codex"
	ModelCopilot     ModelName = "copilot"
	ModelGemini      ModelName = "gemini"
	ModelCursor      ModelName = "cursor"
	ModelDevin       ModelName = "devin"
	ModelDockerAgent ModelName = "docker-agent"
	ModelDroid       ModelName = "droid"
	ModelKiro        ModelName = "kiro"
)

// Provider returns the model provider for the Model, or ok=false if it's unknown.
//
// See "Available services" here: https://docs.docker.com/reference/cli/sbx/secret/set/
//
//goland:noinspection GoUnusedConst
func (model ModelName) Provider() (provider string, ok bool) {
	switch model {
	case ModelClaude:
		return "anthropic", true
	case ModelCodex:
		return "openai", true
	case ModelCopilot:
		return "github", true
	case ModelGemini:
		return "google", true
	default:
		return "", false
	}
}

// Matches checks if the model matches the given known model, by checking if the model name contains
// the known model name (so e.g. "docker/sbx-kit-claude" matches "claude").
func (model ModelName) Matches(knownModel ModelName) bool {
	return strings.Contains(string(model), string(knownModel))
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

func ExpandHomedir(path string, homedir string) (expandedPath string) {
	return strings.ReplaceAll(path, "~", homedir)
}

func ExpandRelativeDir(path string, replacement string) (expandedPath string) {
	split := splitPath(path)
	if len(split) == 0 {
		return path
	}

	topDir := split[0]
	if topDir == "." {
		split[0] = replacement
		return filepath.Join(split...)
	} else {
		return path
	}
}

func CollapseHomedir(path string, homedir string) (collapsedPath string) {
	return strings.Replace(path, homedir, "~", 1)
}

var pathSeparator = string([]byte{os.PathSeparator})

// Splits the given file path into one string for each directory/file in the path.
func splitPath(path string) []string {
	return strings.Split(path, pathSeparator)
}
