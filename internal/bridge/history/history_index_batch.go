package history

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
)

// A cold or resumed history index reads only tree metadata, through a single
// ordered Git session. Payloads still use their separate verified streaming
// path. The caller's Bolt transaction owns all rows and the final head.
func (r *Repository) readHistoryIndexBatch(ctx context.Context, commits []string, accept func(string, []byte) error) error {
	if len(commits) == 0 {
		return nil
	}
	var queries strings.Builder
	for _, commit := range commits {
		if !validHistoryOID(commit) {
			return ErrIntegrity
		}
		queries.WriteString(commit)
		queries.WriteString(":last-event.json\n")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := r.gitCommand(ctx, strings.NewReader(queries.String()), "cat-file", "--batch")
	cmd.Stderr = &boundedOutput{limit: 16 << 10}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	waited := false
	defer func() {
		if !waited {
			cancel()
			_ = cmd.Wait()
		}
	}()
	reader := bufio.NewReaderSize(out, 64<<10)
	for _, commit := range commits {
		header, err := reader.ReadSlice('\n')
		if err != nil {
			return errors.Join(ErrIntegrity, ctx.Err(), err)
		}
		fields := strings.Fields(string(header))
		if len(fields) != 3 || !validHistoryOID(fields[0]) || fields[1] != "blob" {
			return ErrIntegrity
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 || size > 32<<20 {
			return ErrIntegrity
		}
		piece := make([]byte, int(size))
		if _, err := io.ReadFull(reader, piece); err != nil {
			return errors.Join(ErrIntegrity, ctx.Err(), err)
		}
		if newline, err := reader.ReadByte(); err != nil || newline != '\n' {
			return errors.Join(ErrIntegrity, ctx.Err(), err)
		}
		if err := accept(commit, piece); err != nil {
			return err
		}
	}
	if _, err := reader.ReadByte(); err != io.EOF {
		return errors.Join(ErrIntegrity, ctx.Err(), err)
	}
	err = cmd.Wait()
	waited = true
	return errors.Join(ctx.Err(), err)
}
