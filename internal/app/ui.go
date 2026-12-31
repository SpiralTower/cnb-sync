package app

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/term"
)

type terminal struct {
	in           *bufio.Reader
	input        io.Reader
	out          io.Writer
	err          io.Writer
	interactive  bool
	isTerminal   func(int) bool
	readPassword func(int) ([]byte, error)
}

func newTerminal(in io.Reader, out, errOut io.Writer, interactive bool) *terminal {
	return &terminal{
		in:           bufio.NewReader(in),
		input:        in,
		out:          out,
		err:          errOut,
		interactive:  interactive,
		isTerminal:   term.IsTerminal,
		readPassword: term.ReadPassword,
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
	line, err := t.readLine(language, "", "")
	if err != nil {
		return "", err
	}
	if line == "" {
		return defaultValue, nil
	}
	return line, nil
}

func (t *terminal) readLine(language, chinese, english string) (string, error) {
	if chinese != "" || english != "" {
		t.printf(language, "%s: ", "%s: ", message(language, chinese, english))
	}
	line, err := t.in.ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		return "", errors.New(message(language, "输入已结束", "input ended"))
	}
	return strings.TrimSpace(line), nil
}

func (t *terminal) secret(language, chinese, english, current string) (string, error) {
	label := message(language, chinese, english)
	if current != "" {
		label += message(language, "（已设置，直接回车保留）", " (set; press Enter to keep)")
	}
	if t.interactive {
		if file, ok := t.input.(*os.File); ok && t.isTerminal(int(file.Fd())) {
			t.printf(language, "%s: ", "%s: ", label)
			password, err := t.readPassword(int(file.Fd()))
			fmt.Fprintln(t.out)
			if err != nil {
				return "", errors.New(message(language, "读取密码失败", "could not read password"))
			}
			value := strings.TrimSpace(string(password))
			if value == "" {
				return current, nil
			}
			return value, nil
		}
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

func (t *terminal) confirmDeletion(language, name string) (bool, error) {
	value, err := t.prompt(language,
		fmt.Sprintf("确认删除备份项 %s？ [y/N]", name),
		fmt.Sprintf("Delete profile %s? [y/N]", name),
		"")
	if err != nil {
		return false, err
	}
	return value == "y", nil
}

func (t *terminal) choose(language, chinese, english string, count int, defaultValue int) (int, error) {
	return t.chooseRange(language, chinese, english, 1, count, defaultValue)
}

func (t *terminal) chooseRange(language, chinese, english string, minimum, maximum, defaultValue int) (int, error) {
	for {
		value, err := t.prompt(language, chinese, english, strconv.Itoa(defaultValue))
		if err != nil {
			return 0, err
		}
		number, err := strconv.Atoi(value)
		if err == nil && number >= minimum && number <= maximum {
			return number, nil
		}
		t.errorf(language, "请输入 %d 到 %d 之间的序号。\n", "Enter a number from %d to %d.\n", minimum, maximum)
	}
}
