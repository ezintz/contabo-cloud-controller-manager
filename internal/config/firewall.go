package config

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/ezintz/contabo-cloud-controller-manager/internal/firewall"
)

// The section is read entry by entry instead of with the rest of the file: a
// mistake in it may switch off only the firewall part, never the watch over lost
// nodes, and has to name the entry.
type firewallPart struct {
	enabled, dryRun          strictBool
	clusterName, name        string
	allow                    []yaml.Node
	closeDelay, compareEvery duration
}

// strictBool takes only the plain words true and false. The YAML library also reads
// "no" and "off" as false, and nothing but a clear "false" may end a dry run.
type strictBool bool

func (b *strictBool) UnmarshalYAML(value *yaml.Node) error {
	if value.ShortTag() != "!!bool" || value.Value != "true" && value.Value != "false" {
		return fmt.Errorf("line %d: %q has to be true or false, without quotes", value.Line, value.Value)
	}
	*b = value.Value == "true"
	return nil
}

// entries reads a mapping into the places given for its keys and collects every
// mistake. What is left out or empty keeps its value.
func entries(path string, node *yaml.Node, into map[string]any) error {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	if node.IsZero() || node.ShortTag() == "!!null" {
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("%s (line %d) has to have entries of its own such as %s", path, node.Line, slices.Min(slices.Collect(maps.Keys(into))))
	}
	var mistakes []error
	seen := map[string]bool{}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i]
		name := path + "." + key.Value
		place, known := into[key.Value]
		switch {
		case !known:
			mistakes = append(mistakes, fmt.Errorf("%s (line %d) is unknown", name, key.Line))
		case seen[key.Value]:
			mistakes = append(mistakes, fmt.Errorf("%s (line %d) is there twice", name, key.Line))
		default:
			if err := node.Content[i+1].Decode(place); err != nil {
				mistakes = append(mistakes, fmt.Errorf("%s: %w", name, err))
			}
		}
		seen[key.Value] = true
	}
	return errors.Join(mistakes...)
}

// A cluster's name stands in the mark by which the controller knows its firewall, so
// nothing may be in it that could end the mark early.
var clusterName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?$`)

// Ports that give away a server or the whole cluster.
var administration = map[uint16]string{
	2379: "etcd", 6443: "the Kubernetes API", 10250: "the kubelet", 50000: "the API of Talos",
}

// readFirewall returns nil while the part is off, and always together with an error.
// It checks the entries also while the part is off, so that a mistake does not wait
// for the day it is switched on.
func (c *Config) readFirewall(section *yaml.Node) (*firewall.Config, error) {
	f := firewallPart{dryRun: true, closeDelay: duration(firewall.DefaultCloseDelay), compareEvery: duration(firewall.DefaultCompareEvery)}
	mistakes := []error{entries("firewall", section, map[string]any{
		"enabled": &f.enabled, "dryRun": &f.dryRun, "clusterName": &f.clusterName, "name": &f.name,
		"allow": &f.allow, "closeDelay": &f.closeDelay, "compareEvery": &f.compareEvery,
	})}
	wrong := func(format string, args ...any) { mistakes = append(mistakes, fmt.Errorf(format, args...)) }

	read := firewall.Config{
		Enforce: !bool(f.dryRun), Name: f.name, Cluster: f.clusterName, Servers: c.Fence.Servers,
		CloseDelay: time.Duration(f.closeDelay), CompareEvery: time.Duration(f.compareEvery),
	}
	if read.CompareEvery < shortestCompareEvery {
		wrong("firewall.compareEvery is %s, but must be at least %s", read.CompareEvery, shortestCompareEvery)
	}
	if f.clusterName != "" && !clusterName.MatchString(f.clusterName) {
		wrong("firewall.clusterName %q may only have small letters, digits, dots and hyphens, and at most 63 of them", f.clusterName)
	}
	if f.enabled && f.clusterName == "" {
		wrong("firewall.clusterName is empty: it tells this cluster's firewall apart from others in the same Contabo account")
	}
	if read.Name == "" {
		read.Name = "contabo-ccm-" + f.clusterName
	}
	if len(read.Name) > 255 {
		wrong("firewall.name is longer than the 255 characters Contabo allows")
	}
	for i := range f.allow {
		path := fmt.Sprintf("firewall.allow[%d]", i)
		var protocol, numbers string
		if err := entries(path, &f.allow[i], map[string]any{"protocol": &protocol, "ports": &numbers}); err != nil {
			mistakes = append(mistakes, err)
			continue
		}
		ports, err := firewall.ParsePorts(strings.ToLower(protocol), numbers)
		if err != nil {
			wrong("%s (line %d): %w", path, f.allow[i].Line, err)
			continue
		}
		read.Allow = append(read.Allow, ports)
	}
	if err := errors.Join(mistakes...); err != nil {
		return nil, err
	}
	if !f.enabled {
		return nil, nil
	}
	if len(read.Allow) == 0 {
		c.Warnings = append(c.Warnings, "firewall.allow is empty: no port is opened, and those that are open are closed")
	}
	for _, port := range slices.Sorted(maps.Keys(administration)) {
		if slices.ContainsFunc(read.Allow, func(a firewall.Ports) bool { return a.Protocol == "tcp" && a.First <= port && port <= a.Last }) {
			c.Warnings = append(c.Warnings, fmt.Sprintf("firewall.allow has tcp %d, the port of %s: whoever may write a Service can open it to the internet", port, administration[port]))
		}
	}
	return &read, nil
}
