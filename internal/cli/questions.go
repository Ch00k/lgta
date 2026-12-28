package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/mattn/go-isatty"
	"golang.org/x/term"

	"github.com/Ch00k/lgta/internal/review"
)

var errInputEnded = errors.New("the input ended, so nothing was written")

// questions asks the user on a terminal, one line at a time.
type questions struct {
	in  *bufio.Reader
	out io.Writer

	terminal *os.File // that in reads from, or nil
}

func newQuestions(in io.Reader, out io.Writer) *questions {
	q := &questions{in: bufio.NewReader(in), out: out}
	if isTerminal(in) {
		q.terminal, _ = in.(*os.File)
	}

	return q
}

func isTerminal(stream any) bool {
	file, ok := stream.(*os.File)
	return ok && isatty.IsTerminal(file.Fd())
}

func (q *questions) say(format string, args ...any) {
	_, _ = fmt.Fprintln(q.out, review.Printable(fmt.Sprintf(format, args...)))
}

// ask repeats the question until accept returns no error. An empty line stands for the fallback, which can be empty too.
func (q *questions) ask(ctx context.Context, question, fallback string, accept func(answer string) error) error {
	if fallback != "" {
		question += " [" + fallback + "]"
	}

	for {
		_, _ = fmt.Fprint(q.out, review.Printable(question+": "))

		line, err := q.read(ctx)
		if err != nil {
			// The next message gets a line of its own.
			_, _ = fmt.Fprintln(q.out)
			return err
		}

		answer := strings.TrimSpace(line)
		if answer == "" {
			answer = fallback
		}

		if review.Printable(answer) != answer {
			err = errors.New("it has characters that cannot be shown")
		} else {
			err = accept(answer)
		}

		if err == nil {
			return nil
		}

		q.say("Invalid answer: %v.", err)
	}
}

// askHidden asks for a secret, which the terminal does not show. The answer can be empty.
func (q *questions) askHidden(ctx context.Context, question string) (string, error) {
	_, _ = fmt.Fprint(q.out, review.Printable(question+": "))

	line, err := q.readHidden(ctx)
	// The terminal does not show the end of the line either.
	_, _ = fmt.Fprintln(q.out)

	return strings.TrimSpace(line), err
}

func (q *questions) readHidden(ctx context.Context) (string, error) {
	// What is in the buffer is on the screen already.
	if q.terminal == nil || q.in.Buffered() > 0 {
		return q.read(ctx)
	}

	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	fd := int(q.terminal.Fd())

	shown, err := term.GetState(fd)
	if err != nil {
		return "", fmt.Errorf("hiding what you type: %w", err)
	}

	type result struct {
		line []byte
		err  error
	}

	results := make(chan result, 1)

	go func() {
		line, err := term.ReadPassword(fd)
		results <- result{line, err}
	}()

	select {
	case <-ctx.Done():
		// The reading goes on in the background and would leave the terminal as it is now.
		return "", errors.Join(ctx.Err(), term.Restore(fd, shown))
	case got := <-results:
		if errors.Is(got.err, io.EOF) {
			return "", errInputEnded
		}

		return string(got.line), got.err
	}
}

// read returns the next line. Between the questions nothing reads from the terminal, because a command that prints a
// secret can ask for a password there.
func (q *questions) read(ctx context.Context) (string, error) {
	if ctx.Err() != nil {
		return "", ctx.Err()
	}

	lines := make(chan string, 1)

	// Reading from a terminal cannot be interrupted, so it goes on in the background when the context ends.
	go func() {
		defer close(lines)

		if line, err := q.in.ReadString('\n'); err == nil || line != "" {
			lines <- line
		}
	}()

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case line, ok := <-lines:
		if !ok {
			return "", errInputEnded
		}

		return line, nil
	}
}

// confirm asks a question whose default answer is yes.
func (q *questions) confirm(ctx context.Context, question string) (bool, error) {
	return q.confirmOr(ctx, question, "y")
}

// confirmOr is like confirm with y or n as the default answer.
func (q *questions) confirmOr(ctx context.Context, question, fallback string) (bool, error) {
	yes := false

	err := q.ask(ctx, question+" (y/n)", fallback, func(answer string) error {
		switch strings.ToLower(answer) {
		case "y", "yes":
			yes = true
		case "n", "no":
			yes = false
		default:
			return errors.New("answer y or n")
		}

		return nil
	})

	return yes, err
}

// choose lets the user pick one of the options and returns its index. The fallback is an index too.
func (q *questions) choose(ctx context.Context, question string, options []string, fallback int) (int, error) {
	var picked int

	q.list(question, options)

	err := q.ask(ctx, "Number", strconv.Itoa(fallback+1), func(answer string) error {
		var err error

		picked, err = parseNumber(answer, len(options))

		return err
	})

	return picked, err
}

// chooseSeveral is like choose for one or more options. The indexes come back in the order of the options.
func (q *questions) chooseSeveral(
	ctx context.Context,
	question string,
	options []string,
	fallback []int,
) ([]int, error) {
	var picked []int

	numbers := make([]string, len(fallback))
	for i, index := range fallback {
		numbers[i] = strconv.Itoa(index + 1)
	}

	q.list(question, options)

	err := q.ask(ctx, "Numbers, comma-separated", strings.Join(numbers, ","), func(answer string) error {
		picked = nil

		for _, part := range splitList(answer) {
			index, err := parseNumber(part, len(options))
			if err != nil {
				return err
			}

			picked = append(picked, index)
		}

		if len(picked) == 0 {
			return errors.New("pick at least one")
		}

		slices.Sort(picked)
		picked = slices.Compact(picked)

		return nil
	})

	return picked, err
}

func (q *questions) list(question string, options []string) {
	q.say("\n%s", question)

	for i, option := range options {
		q.say("  %d  %s", i+1, option)
	}
}

func parseNumber(text string, count int) (int, error) {
	number, err := strconv.Atoi(text)
	if err != nil || number < 1 || number > count {
		return 0, fmt.Errorf("enter a number from 1 to %d", count)
	}

	return number - 1, nil
}

// splitList splits an answer at commas and spaces.
func splitList(answer string) []string {
	return strings.FieldsFunc(answer, func(char rune) bool { return char == ',' || unicode.IsSpace(char) })
}
