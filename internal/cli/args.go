package cli

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/Xara-AI/ferry/internal/client"
)

// parseArgs parses flags anywhere among positional arguments
// ("ferry deploy p s --revision x" and "ferry deploy --revision x p s").
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// apiClient builds a client from FERRY_URL and FERRY_TOKEN.
func apiClient() (*client.Client, error) {
	url, token := os.Getenv("FERRY_URL"), os.Getenv("FERRY_TOKEN")
	if url == "" || token == "" {
		return nil, fmt.Errorf("set FERRY_URL (e.g. http://localhost:8090) and FERRY_TOKEN to talk to a ferry server")
	}
	return client.New(url, token), nil
}

func usage(fs *flag.FlagSet, stderr io.Writer, line string) {
	fs.Usage = func() {
		_, _ = fmt.Fprint(stderr, "Usage: "+line+"\n")
		hasFlags := false
		fs.VisitAll(func(*flag.Flag) { hasFlags = true })
		if hasFlags {
			_, _ = fmt.Fprint(stderr, "\nFlags:\n")
			fs.PrintDefaults()
		}
	}
}
