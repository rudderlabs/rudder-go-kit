// Package compose runs Docker Compose projects and exposes service details to tests.
//
// This package is planned for deprecation. New tests should start their
// containers with testhelper/docker/resource, which this module already offers.
package compose

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/rudderlabs/rudder-go-kit/testhelper/rand"
)

// Allow lines up to 1 MiB plus a trailing CRLF; bufio.Scanner counts the delimiter against the limit.
const maxScannerTokenSize = 1<<20 + 2

type Compose struct {
	file  File
	names map[string]string
	ports map[string]map[int]int
	env   map[string]map[string]string

	name string
}

type containerInfo struct {
	ID         string
	Service    string
	Publishers []publisher
}

type containerConfig struct {
	Env []string `json:"Env"`
}

// Publishers: {"URL":"","TargetPort":8123,"PublishedPort":0,"Protocol":"tcp"}
type publisher struct {
	Protocol      string
	URL           string
	TargetPort    int
	PublishedPort int
}

func New(file File) (*Compose, error) {
	return &Compose{
		name: "test_" + strings.ToLower(rand.String(20)),
		file: file,
	}, nil
}

func (c *Compose) Stop(ctx context.Context) error {
	cmd := exec.CommandContext(
		ctx, "docker",
		"compose",
		"-p", c.name,

		"down",
		"--timeout", "0",
		"--rmi", "local",
		"--volumes",
	)
	o, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker compose down: output: %s, err: %w", string(o), err)
	}

	return nil
}

func (c *Compose) Start(ctx context.Context) error {
	args := []string{
		"compose",
		"-p", c.name,
	}

	cmd := exec.CommandContext(ctx, "docker", args...)

	c.file.apply(cmd)

	cmd.Args = append(cmd.Args, "up", "--detach", "--wait")

	o, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("docker compose up: output: %s, err: %w", string(o), err)
	}

	err = c.extractServiceInfo(ctx)
	if err != nil {
		return fmt.Errorf("docker compose up: extract service info: %w", err)
	}

	return nil
}

func (c *Compose) Port(service string, port int) (int, error) {
	s, ok := c.ports[service]
	if !ok {
		return 0, fmt.Errorf("no service %q found", service)
	}

	p, ok := s[port]
	if !ok {
		return 0, fmt.Errorf("port %d is not published", port)
	}
	if p == 0 {
		return 0, fmt.Errorf("service %q port %d is not published", service, port)
	}

	return p, nil
}

func (c *Compose) Exec(ctx context.Context, service string, command ...string) (string, error) {
	name, ok := c.names[service]
	if !ok {
		return "", fmt.Errorf("no service %q found", service)
	}

	args := []string{
		"exec",
		"-t",
		name,
	}
	args = append(args, command...)

	cmd := exec.CommandContext(ctx, "docker", args...)
	o, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker exec: output: %s, err: %w", string(o), err)
	}

	return string(o), nil
}

func (c *Compose) Env(service, name string) (string, error) {
	kv, ok := c.env[service]
	if !ok {
		return "", fmt.Errorf("no service %q found", service)
	}

	v, ok := kv[name]
	if !ok {
		return "", fmt.Errorf("environment variable %q is not published", name)
	}

	return v, nil
}

func (c *Compose) extractServiceInfo(ctx context.Context) error {
	return c.loadServiceInfo(ctx, c.ps, c.config)
}

func (c *Compose) loadServiceInfo(
	ctx context.Context,
	psFn func(context.Context) ([]containerInfo, error),
	configFn func(context.Context, ...string) ([]containerConfig, error),
) error {
	psInfo, err := psFn(ctx)
	if err != nil {
		return err
	}

	c.populateContainers(psInfo)
	if len(psInfo) == 0 {
		clear(c.env)
		return fmt.Errorf("project %q has no running container", c.name)
	}

	ids := make([]string, len(psInfo))
	for i, info := range psInfo {
		ids[i] = info.ID
	}

	configs, err := configFn(ctx, ids...)
	if err != nil {
		// Clear env from any earlier Start; names and ports already reflect the new containers.
		c.env = make(map[string]map[string]string)
		return err
	}

	return c.populateServiceInfo(psInfo, configs)
}

func (c *Compose) populateContainers(psInfo []containerInfo) {
	c.names = make(map[string]string, len(psInfo))
	c.ports = make(map[string]map[int]int, len(psInfo))
	for _, info := range psInfo {
		c.names[info.Service] = info.ID
		c.ports[info.Service] = extractPorts(info.Publishers)
	}
}

func (c *Compose) populateServiceInfo(psInfo []containerInfo, configs []containerConfig) error {
	if len(configs) != len(psInfo) {
		// Clear env so a mismatched inspect result cannot expose stale values.
		c.env = make(map[string]map[string]string)
		return fmt.Errorf("container config count mismatch: got %d, want %d", len(configs), len(psInfo))
	}

	c.env = make(map[string]map[string]string, len(configs))
	for i, config := range configs {
		c.env[psInfo[i].Service] = parseEnv(config.Env)
	}

	return nil
}

func extractPorts(publishers []publisher) map[int]int {
	ports := make(map[int]int, len(publishers))
	for _, pub := range publishers {
		if pub.PublishedPort == 0 {
			if _, ok := ports[pub.TargetPort]; ok {
				continue
			}
		}
		ports[pub.TargetPort] = pub.PublishedPort
	}
	return ports
}

func parseEnv(entries []string) map[string]string {
	env := make(map[string]string, len(entries))
	for _, entry := range entries {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		env[k] = v
	}
	return env
}

func (c *Compose) config(ctx context.Context, id ...string) ([]containerConfig, error) {
	args := []string{
		"inspect",
		"--format={{json .Config}}",
	}
	args = append(args, id...)

	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = os.Environ() // TODO: remove this

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("docker inspect: stdout: %s, stderr: %s: %w", stdout.String(), stderr.String(), err)
	}

	configs, err := parseJSONLines[containerConfig](stdout.Bytes())
	if err != nil {
		if stderr.Len() > 0 {
			return nil, fmt.Errorf("docker inspect: stderr: %s, err: %w", stderr.String(), err)
		}
		return nil, fmt.Errorf("docker inspect: %w", err)
	}

	return configs, nil
}

func (c *Compose) ps(ctx context.Context) ([]containerInfo, error) {
	cmd := exec.CommandContext(
		ctx, "docker",
		"compose",
		"-p", c.name,
		"ps",
		"--format", "json",
	)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("docker compose ps: stdout: %s, stderr: %s: %w", stdout.String(), stderr.String(), err)
	}

	infos, err := parseJSONLines[containerInfo](stdout.Bytes())
	if err != nil {
		if stderr.Len() > 0 {
			return nil, fmt.Errorf("docker compose ps: stderr: %s, err: %w", stderr.String(), err)
		}
		return nil, fmt.Errorf("docker compose ps: %w", err)
	}

	return infos, nil
}

func parseJSONLines[T any](data []byte) ([]T, error) {
	var items []T
	if err := json.Unmarshal(data, &items); err == nil {
		return items, nil
	}

	scanner := bufio.NewScanner(bytes.NewReader(data))
	// Raise the default 64 KiB limit because container inspect/ps JSON lines can exceed it.
	scanner.Buffer(make([]byte, bufio.MaxScanTokenSize), maxScannerTokenSize)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) > 1<<20 {
			return nil, fmt.Errorf("scan: %w", bufio.ErrTooLong)
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}

		var item T
		if err := json.Unmarshal(line, &item); err != nil {
			return nil, fmt.Errorf("unmarshal: %s, err: %w", string(line), err)
		}
		items = append(items, item)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan: %w", err)
	}

	return items, nil
}
