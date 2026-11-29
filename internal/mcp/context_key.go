package mcp

import (
	"errors"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
)

func requireContextWriteKey(req mcp.CallToolRequest) (string, error) {
	key, err := req.RequireString("key")
	if err != nil {
		return "", err
	}
	path, _ := req.GetArguments()["path"].(bool)
	if strings.ContainsAny(key, ".[") && !path {
		return "", errors.New(`key contains "." or "["; pass path: true to write a context path`)
	}
	return key, nil
}
