package ui

import (
	"bytes"
	"encoding/json"
	"io"
	"strconv"

	f "github.com/wailsapp/wails/v3/pkg/fluidui"
)

const previewSize = 64 << 10

// Consume tokens in order so duplicate object keys and large integers
// survive the preview. Edits and exports always start with the source bytes.
func jsonTree(raw []byte) ([]f.TreeNode, bool) {
	if len(raw) > previewSize {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var nodes []f.TreeNode
	var read func(string, string, int) bool
	read = func(parent, name string, depth int) bool {
		if depth > 48 || len(nodes) >= 2000 {
			return false
		}
		token, err := dec.Token()
		if err != nil {
			return false
		}
		index := len(nodes)
		id := strconv.Itoa(index + 1)
		node := f.TreeNode{ID: id, Parent: parent, Text: name}
		delim, branch := token.(json.Delim)
		if !branch {
			v, err := json.Marshal(token)
			if err != nil {
				return false
			}
			node.Detail = string(v)
			nodes = append(nodes, node)
			return true
		}
		if delim != '{' && delim != '[' {
			return false
		}
		nodes = append(nodes, node)
		count := 0
		for dec.More() {
			key, ok := jsonChildName(dec, delim, count)
			if !ok || !read(id, key, depth+1) {
				return false
			}
			count++
		}
		if _, err = dec.Token(); err != nil {
			return false
		}
		nodes[index].Branch = count > 0
		nodes[index].Detail = "{" + strconv.Itoa(count) + "}"
		if delim == '[' {
			nodes[index].Detail = "[" + strconv.Itoa(count) + "]"
		}
		return true
	}
	if !read("", "$", 0) {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return nodes, true
}

func jsonChildName(dec *json.Decoder, delim json.Delim, index int) (string, bool) {
	if delim == '[' {
		return "[" + strconv.Itoa(index) + "]", true
	}
	token, err := dec.Token()
	key, ok := token.(string)
	if err != nil || !ok {
		return "", false
	}
	return strconv.Quote(key), true
}
