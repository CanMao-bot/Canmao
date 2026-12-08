package workspace

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	store "gobot/store/workspace"
)

type sourceLines struct {
	path        string
	first, last int
}

// rg reads a bounded virtual text stream, never arbitrary paths. Each file is
// opened through os.Root; an external rg process cannot follow a replaced link,
// read parent/global ignore files, or use user-controlled command-line flags.
func (s *Service) search(ctx context.Context, args map[string]interface{}) (string, error) {
	pattern, _ := args["pattern"].(string)
	if pattern == "" || len(pattern) > 8192 {
		return "", fmt.Errorf("pattern需为1到8192字节")
	}
	glob, _ := args["glob"].(string)
	if glob != "" && !doublestar.ValidatePattern(glob) {
		return "", fmt.Errorf("无效glob表达式")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	h, err := s.store.Open(ctx)
	if err != nil {
		return "", err
	}
	defer h.Close()
	name, _ := args["path"].(string)
	rel, err := h.Relative(name)
	if err != nil {
		return "", err
	}
	start := number(args, "offset", 0, 10000)
	limit := number(args, "limit", 10, 50)
	if limit < 1 {
		limit = 1
	}
	var input bytes.Buffer
	var sources []sourceLines
	line := 1
	skipped, scanned := 0, 0
	partial := false
	h.Mu.RLock()
	err = fs.WalkDir(h.Root.FS(), filepath.ToSlash(rel), func(name string, e fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if e.Type()&os.ModeSymlink != 0 {
			skipped++
			return nil
		}
		if e.IsDir() {
			if e.Name() == ".trash" {
				return fs.SkipDir
			}
			return nil
		}
		if glob != "" {
			matched, _ := doublestar.Match(glob, name)
			if !matched {
				matched, _ = doublestar.Match(glob, path.Base(name))
			}
			if !matched {
				return nil
			}
		}
		if scanned >= 2000 || input.Len() >= 32<<20 {
			partial = true
			return fs.SkipAll
		}
		data, readErr := store.ReadRegular(h.Root, filepath.FromSlash(name), 4<<20)
		if readErr != nil {
			skipped++
			partial = true
			return nil
		}
		if bytes.IndexByte(data, 0) >= 0 {
			skipped++
			return nil
		}
		if input.Len()+len(data)+1 > 32<<20 {
			partial = true
			return fs.SkipAll
		}
		scanned++
		if len(data) == 0 {
			return nil
		}
		if data[len(data)-1] != '\n' {
			data = append(data, '\n')
		}
		count := bytes.Count(data, []byte{'\n'})
		sources = append(sources, sourceLines{name, line, line + count - 1})
		line += count
		_, _ = input.Write(data)
		return nil
	})
	h.Mu.RUnlock()
	if err != nil {
		return "", err
	}
	command := []string{"--no-config", "--no-ignore", "--line-number", "--no-heading", "--color=never", "--text", "--max-columns=400", "--max-columns-preview", "--max-count", strconv.Itoa(start + limit + 1)}
	if fixed, _ := args["fixed_strings"].(bool); fixed {
		command = append(command, "--fixed-strings")
	}
	if fold, _ := args["ignore_case"].(bool); fold {
		command = append(command, "--ignore-case")
	}
	command = append(command, "-e", pattern, "--")
	cmd := exec.CommandContext(ctx, s.rgBinary, command...)
	cmd.Stdin = &input
	cmd.WaitDelay = time.Second
	configureProcess(cmd)
	// stdin is the only search source; current directory contains no workspace.
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	if ctx.Err() != nil {
		return "", fmt.Errorf("rg搜索中断: %w", ctx.Err())
	}
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return "", fmt.Errorf("rg执行失败（请安装ripgrep或配置workspace.rg_binary）: %w; %s", err, stderr.String())
		}
	}
	rows := []interface{}{}
	seen := 0
	more := false
	scanner := bufio.NewScanner(&stdout)
	for scanner.Scan() {
		prefix, text, ok := strings.Cut(scanner.Text(), ":")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(prefix)
		if err != nil {
			continue
		}
		index := sort.Search(len(sources), func(i int) bool { return sources[i].last >= n })
		if index >= len(sources) {
			continue
		}
		if seen < start {
			seen++
			continue
		}
		row := map[string]interface{}{"path": sources[index].path, "line": n - sources[index].first + 1, "text": text}
		candidate := append(rows, row)
		if len(rows) >= limit || len([]rune(encode(candidate))) > s.budget-350 {
			if len(rows) == 0 {
				return "", fmt.Errorf("搜索结果过长，请缩小path范围或增加tool_result_max")
			}
			more = true
			break
		}
		rows = candidate
		seen++
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	out := map[string]interface{}{"matches": rows, "offset": start, "scanned_files": scanned, "skipped": skipped, "partial": partial}
	if more {
		out["next_offset"] = start + len(rows)
	}
	return encode(out), nil
}
