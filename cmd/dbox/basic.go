package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xen0bit/dbox/internal/d1/assets"
	"github.com/xen0bit/dbox/internal/decide"
	"github.com/xen0bit/dbox/internal/llm"
	"github.com/xen0bit/dbox/internal/sandbox"
)

func cacheDir() string {
	if d := os.Getenv("DBOX_CACHE_DIR"); d != "" {
		return d
	}
	d, err := os.UserCacheDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "dbox-cache")
	}
	return filepath.Join(d, "dbox")
}

func dataDir() string {
	if d := os.Getenv("DBOX_DATA_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "dbox")
}

func openWorkspace(ctx context.Context, dir string) (*sandbox.Workspace, error) {
	return sandbox.Open(ctx, sandbox.Config{HostDir: dir, CacheDir: filepath.Join(cacheDir(), "wazero")})
}

func init() {
	register("exec", "run one shell command in the sandbox: dbox exec [--mount DIR] -- CMD", func(ctx context.Context, args []string) error {
		fs := flag.NewFlagSet("exec", flag.ExitOnError)
		mount := fs.String("mount", "", "folder to mount")
		timeout := fs.Duration("timeout", 30*time.Second, "command timeout")
		fs.Parse(args)
		w, err := openWorkspace(ctx, *mount)
		if err != nil {
			return err
		}
		defer w.Close()
		r, err := w.Exec(ctx, strings.Join(fs.Args(), " "), sandbox.ExecOptions{Timeout: *timeout})
		if err != nil {
			return err
		}
		os.Stdout.WriteString(r.Stdout)
		os.Stderr.WriteString(r.Stderr)
		if r.ExitCode != 0 {
			os.Exit(r.ExitCode)
		}
		return nil
	})

	register("sh", "line-at-a-time shell in the sandbox (/diff, /apply, /sync)", func(ctx context.Context, args []string) error {
		fs := flag.NewFlagSet("sh", flag.ExitOnError)
		mount := fs.String("mount", "", "folder to mount")
		fs.Parse(args)
		if *mount == "" && fs.NArg() > 0 {
			*mount = fs.Arg(0)
		}
		w, err := openWorkspace(ctx, *mount)
		if err != nil {
			return err
		}
		defer w.Close()
		fmt.Fprintf(os.Stderr, "booted in %v; /work is a writable copy of %s\n", w.Boot.Round(time.Millisecond), w.HostDir())
		in := bufio.NewScanner(os.Stdin)
		for fmt.Fprint(os.Stderr, "$ "); in.Scan(); fmt.Fprint(os.Stderr, "$ ") {
			line := strings.TrimSpace(in.Text())
			switch {
			case line == "":
			case line == "/sync":
				ch, err := w.Sync(ctx)
				fmt.Println(ch, err)
			case line == "/diff":
				if _, err := w.Sync(ctx); err != nil {
					fmt.Println(err)
				}
				fmt.Print(w.Diff())
			case line == "/apply":
				done, err := w.Apply()
				fmt.Println("applied", done, err)
			case line == "/exit":
				return nil
			default:
				r, err := w.Exec(ctx, line, sandbox.ExecOptions{})
				if err != nil {
					fmt.Println(err)
					continue
				}
				os.Stdout.WriteString(r.Stdout)
				os.Stderr.WriteString(r.Stderr)
				if r.ExitCode != 0 {
					fmt.Fprintf(os.Stderr, "[exit %d]\n", r.ExitCode)
				}
			}
		}
		return nil
	})

	register("ask", "ask d1 a raw request: dbox ask < {\"state\":..., \"questions\":{...}} (JSON, or JSONL of many)", func(ctx context.Context, args []string) error {
		fs := flag.NewFlagSet("ask", flag.ExitOnError)
		fs.Parse(args)
		var in io.Reader = os.Stdin
		if fs.NArg() > 0 {
			f, err := os.Open(fs.Arg(0))
			if err != nil {
				return err
			}
			defer f.Close()
			in = f
		}
		d := &decide.D1{Opts: decide.Options()}
		m, err := d.Open(ctx)
		if err != nil {
			return err
		}
		info := m.Info()
		fmt.Fprintf(os.Stderr, "d1 on %s in %v %s\n", info.Device, d.Load.Round(time.Millisecond), info.Fallback)
		dec := json.NewDecoder(in)
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		for {
			var req struct {
				State     any            `json:"state"`
				Questions map[string]any `json:"questions"`
			}
			if err := dec.Decode(&req); err == io.EOF {
				return nil
			} else if err != nil {
				return err
			}
			a, err := d.Ask(ctx, req.State, req.Questions)
			if err != nil {
				return err
			}
			enc.Encode(a)
		}
	})

	register("doctor", "check the sandbox image, d1, ONNX Runtime/CUDA, llama-server and LFM3", func(ctx context.Context, args []string) error {
		ok := true
		check := func(name string, err error, detail string) {
			mark := "ok  "
			if err != nil {
				mark, ok, detail = "FAIL", false, err.Error()
			}
			fmt.Printf("%s %-14s %s\n", mark, name, detail)
		}
		wasm, err := sandbox.FindWasm()
		check("sandbox image", err, wasm)
		if err == nil {
			t := time.Now()
			w, err := openWorkspace(ctx, "")
			var detail string
			if err == nil {
				r, e := w.Exec(ctx, "uname -m; rg --version | head -1; python3 -V", sandbox.ExecOptions{})
				err = e
				detail = fmt.Sprintf("booted in %v: %s", time.Since(t).Round(time.Millisecond), strings.ReplaceAll(strings.TrimSpace(r.Stdout), "\n", ", "))
				w.Close()
			}
			check("sandbox boot", err, detail)
		}
		g := assets.FindGPU(&assets.Options{})
		var gerr error
		if !g.Usable() {
			gerr = fmt.Errorf("%s", g.Why())
		}
		check("cuda", gerr, "driver "+g.Driver)
		d := &decide.D1{Opts: decide.Options()}
		m, err := d.Open(ctx)
		detail := ""
		if err == nil {
			i := m.Info()
			detail = fmt.Sprintf("%s rev %.8s on %s (%s) loaded in %v %s", i.Repo, i.Revision, i.Device, i.Variant, d.Load.Round(time.Millisecond), i.Fallback)
			t := time.Now()
			_, err = d.Ask(ctx, "The build failed with exit code 2.", map[string]any{"failed": map[string]any{"type": "noul", "instructions": "Did the build fail?"}})
			detail += fmt.Sprintf("; first ask %v", time.Since(t).Round(time.Millisecond))
		}
		check("d1", err, detail)
		bin, err := llm.FindServer()
		check("llama-server", err, bin)
		model, err := llm.FindModel()
		check("lfm3 model", err, model)
		if bin != "" && model != "" {
			s, err := llm.Start(ctx, llm.ServerConfig{Bin: bin, Model: model, LogPath: filepath.Join(os.TempDir(), "dbox-doctor-llama.log")})
			detail := ""
			if err == nil {
				detail = fmt.Sprintf("loaded in %v", s.Load.Round(time.Millisecond))
				r, e := s.Complete(ctx, llm.Request{Prompt: llm.ChatML([]llm.Message{{Role: "user", Content: "Say ok."}}, false, ""), MaxTokens: 4})
				err = e
				if r != nil {
					detail += fmt.Sprintf("; replied %q", r.Text)
				}
				s.Stop()
			}
			check("lfm3 serve", err, detail)
		}
		if !ok {
			return fmt.Errorf("some checks failed")
		}
		return nil
	})
}
