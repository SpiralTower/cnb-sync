package app

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

type terminal struct {
	in          *bufio.Reader
	out         io.Writer
	err         io.Writer
	interactive bool
}

func newTerminal(in io.Reader, out, errOut io.Writer, interactive bool) *terminal {
	return &terminal{
		in:          bufio.NewReader(in),
		out:         out,
		err:         errOut,
		interactive: interactive,
	}
}

func (t *terminal) printf(language, chinese, english string, values ...any) {
	fmt.Fprintf(t.out, message(language, chinese, english), values...)
}

func (t *terminal) errorf(language, chinese, english string, values ...any) {
	fmt.Fprintf(t.err, message(language, chinese, english), values...)
}

func (t *terminal) prompt(language, chinese, english, defaultValue string) (string, error) {
	if defaultValue != "" {
		t.printf(language, "%s [%s]: ", "%s [%s]: ", message(language, chinese, english), defaultValue)
	} else {
		t.printf(language, "%s: ", "%s: ", message(language, chinese, english))
	}
	line, err := t.in.ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		return "", errors.New(message(language, "输入已结束", "input ended"))
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return defaultValue, nil
	}
	return line, nil
}

func (t *terminal) secret(language, chinese, english, current string) (string, error) {
	label := message(language, chinese, english)
	if current != "" {
		label += message(language, "（已设置，直接回车保留）", " (set; press Enter to keep)")
	}
	value, err := t.prompt(language, label, label, "")
	if err != nil {
		return "", err
	}
	if value == "" {
		return current, nil
	}
	return value, nil
}

func (t *terminal) confirm(language, chinese, english string, defaultValue bool) (bool, error) {
	suffix := message(language, "[Y/n]", "[Y/n]")
	if !defaultValue {
		suffix = message(language, "[y/N]", "[y/N]")
	}
	value, err := t.prompt(language, message(language, chinese, english)+" "+suffix, message(language, chinese, english)+" "+suffix, "")
	if err != nil {
		return false, err
	}
	switch strings.ToLower(value) {
	case "", "y", "yes", "是":
		return defaultValue || value != "", nil
	case "n", "no", "否":
		return false, nil
	default:
		return false, errors.New(message(language, "请输入 y 或 n", "enter y or n"))
	}
}

func (t *terminal) choose(language, chinese, english string, count int, defaultValue int) (int, error) {
	for {
		value, err := t.prompt(language, chinese, english, strconv.Itoa(defaultValue))
		if err != nil {
			return 0, err
		}
		number, err := strconv.Atoi(value)
		if err == nil && number >= 1 && number <= count {
			return number, nil
		}
		t.errorf(language, "请输入 1 到 %d 之间的序号。\n", "Enter a number from 1 to %d.\n", count)
	}
}
