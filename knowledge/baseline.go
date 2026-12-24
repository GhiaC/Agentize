package knowledge

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ghiac/agentize/model"
	"gopkg.in/yaml.v3"
)

// LoadBaseline reads static knowledge files. A missing knowledge directory is
// an intentional empty baseline; it is not created and does not produce events.
func LoadBaseline(rootPath string) (State, error) {
	baseline := State{Nodes: map[string]Node{}}
	if strings.TrimSpace(rootPath) == "" {
		baseline.BaselineHash = baselineHash(baseline.Nodes)
		return baseline, nil
	}
	rootPath, err := filepath.Abs(rootPath)
	if err != nil {
		return State{}, fmt.Errorf("resolve knowledge path: %w", err)
	}
	if _, err := os.Stat(rootPath); errors.Is(err, os.ErrNotExist) {
		baseline.BaselineHash = baselineHash(baseline.Nodes)
		return baseline, nil
	} else if err != nil {
		return State{}, fmt.Errorf("stat knowledge path: %w", err)
	}
	rootDir := filepath.Join(rootPath, "root")
	if _, err := os.Stat(rootDir); errors.Is(err, os.ErrNotExist) {
		baseline.BaselineHash = baselineHash(baseline.Nodes)
		return baseline, nil
	} else if err != nil {
		return State{}, fmt.Errorf("stat knowledge root: %w", err)
	}

	var paths []string
	if err := filepath.WalkDir(rootDir, func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() {
			return nil
		}
		relative, err := filepath.Rel(rootPath, current)
		if err != nil {
			return err
		}
		paths = append(paths, filepath.ToSlash(relative))
		return nil
	}); err != nil {
		return State{}, fmt.Errorf("walk knowledge baseline: %w", err)
	}
	sort.Strings(paths)
	for _, nodePath := range paths {
		node, err := loadStaticNode(filepath.Join(rootPath, filepath.FromSlash(nodePath)), nodePath)
		if err != nil {
			return State{}, err
		}
		baseline.Nodes[nodePath] = node
	}
	baseline.BaselineHash = baselineHash(baseline.Nodes)
	return baseline, nil
}

func loadStaticNode(directory, nodePath string) (Node, error) {
	node := Node{Path: nodePath, ID: nodePath, Auth: model.Auth{Inherit: true, Users: map[string]*model.Permissions{}}}
	if data, err := os.ReadFile(filepath.Join(directory, "node.yaml")); err == nil {
		var metadata model.NodeMeta
		if err := yaml.Unmarshal(data, &metadata); err != nil {
			return Node{}, fmt.Errorf("parse %s/node.yaml: %w", nodePath, err)
		}
		node.ID, node.Title, node.Description, node.Summary, node.Auth = metadata.ID, metadata.Title, metadata.Description, metadata.Summary, metadata.Auth
		if node.ID == "" {
			node.ID = nodePath
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Node{}, fmt.Errorf("read %s/node.yaml: %w", nodePath, err)
	}
	if data, err := os.ReadFile(filepath.Join(directory, "node.md")); err == nil {
		node.Content = string(data)
	} else if !errors.Is(err, os.ErrNotExist) {
		return Node{}, fmt.Errorf("read %s/node.md: %w", nodePath, err)
	}
	if data, err := os.ReadFile(filepath.Join(directory, "tools.json")); err == nil {
		var tools struct {
			Tools []model.Tool `json:"tools"`
		}
		if err := json.Unmarshal(data, &tools); err != nil {
			return Node{}, fmt.Errorf("parse %s/tools.json: %w", nodePath, err)
		}
		for i := range tools.Tools {
			if tools.Tools[i].Status == "" {
				tools.Tools[i].Status = model.ToolStatusActive
			}
		}
		node.Tools = tools.Tools
	} else if !errors.Is(err, os.ErrNotExist) {
		return Node{}, fmt.Errorf("read %s/tools.json: %w", nodePath, err)
	}
	return node, nil
}
