package hub

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"energon/internal/api"
)

// llmScript runs inside the stock Ollama image: start the server, pull the
// model into the worker's /cache, and answer /in/prompt.txt into
// /out/response.txt. Timing stats (--verbose) go to the job log.
const llmScript = `set -e
export OLLAMA_MODELS=/cache/ollama
ollama serve >/tmp/ollama.log 2>&1 &
i=0
until ollama list >/dev/null 2>&1; do
  i=$((i+1)); [ $i -lt 60 ] || { cat /tmp/ollama.log; echo "ollama did not start"; exit 1; }
  sleep 1
done
grep -a 'inference compute' /tmp/ollama.log | sed 's/.*msg=//' || true
echo "pulling $MODEL"
ollama pull "$MODEL" >/tmp/pull.log 2>&1 || { tail -c 2000 /tmp/pull.log; exit 1; }
echo "generating"
if ! ollama run --verbose "$MODEL" < /in/prompt.txt > /out/response.txt 2>/tmp/run.log; then
  tail -c 4000 /tmp/run.log; exit 1
fi
# Ollama draws spinners even without a terminal: keep only the timing stats.
sed 's/\x1b\[[0-9;?]*[a-zA-Z]/\n/g' /tmp/run.log | grep -aE '^(total|load|prompt eval|eval) (duration|count|rate)' || true
echo "wrote /out/response.txt ($(wc -c < /out/response.txt) bytes)"
`

// Kinds of job the UI offers.
var kinds = []struct{ ID, Label string }{
	{"llm", "LLM prompt"},
	{"image", "Image generation"},
	{"container", "Any container"},
}

// form is what buildSpec needs from the submit form.
type form interface {
	FormValue(string) string
}

// buildSpec turns the submit form into a job. It also returns preset files to
// write into /in (name -> content) and the parameters shown on the job page.
func (s *Server) buildSpec(f form) (j *Job, inputs map[string]string, err error) {
	kind := f.FormValue("kind")
	j = &Job{Kind: kind, Params: map[string]string{}}
	inputs = map[string]string{}
	j.Priority, _ = strconv.Atoi(f.FormValue("priority"))
	timeoutMin, _ := strconv.Atoi(f.FormValue("timeout_min"))
	if timeoutMin <= 0 {
		timeoutMin = 360
	}
	j.Spec.TimeoutSec = timeoutMin * 60
	j.Spec.OS = f.FormValue("os")
	j.Spec.Worker = strings.TrimSpace(f.FormValue("worker"))
	j.Spec.MinVRAMMB, _ = strconv.Atoi(f.FormValue("min_vram_mb"))
	j.Name = strings.TrimSpace(f.FormValue("name"))

	switch kind {
	case "llm":
		prompt := strings.TrimSpace(f.FormValue("prompt"))
		if prompt == "" {
			return nil, nil, errors.New("a prompt is required")
		}
		model := strings.TrimSpace(f.FormValue("model"))
		if model == "" {
			model = "llama3.2:3b"
		}
		inputs["prompt.txt"] = prompt + "\n"
		j.Params["model"] = model
		j.Params["prompt"] = prompt
		j.Spec.Image = s.cfg.LLMImage
		j.Spec.Entrypoint = []string{"/bin/sh", "-c"}
		j.Spec.Command = []string{llmScript}
		j.Spec.Env = map[string]string{"MODEL": model}
		j.Spec.GPU = true
		if j.Name == "" {
			j.Name = model + ": " + clip(prompt, 60)
		}
	case "image":
		prompt := strings.TrimSpace(f.FormValue("prompt"))
		if prompt == "" {
			return nil, nil, errors.New("a prompt is required")
		}
		inputs["prompt.txt"] = prompt
		if neg := strings.TrimSpace(f.FormValue("negative")); neg != "" {
			inputs["negative.txt"] = neg
			j.Params["negative"] = neg
		}
		env := map[string]string{}
		for _, k := range []string{"model", "steps", "width", "height", "guidance", "seed", "count"} {
			if v := strings.TrimSpace(f.FormValue(k)); v != "" {
				env[strings.ToUpper(k)] = v
				j.Params[k] = v
			}
		}
		j.Params["prompt"] = prompt
		j.Spec.Image = s.cfg.ImageGenImage
		j.Spec.Env = env
		j.Spec.GPU = true
		if j.Name == "" {
			j.Name = "image: " + clip(prompt, 60)
		}
	case "container":
		j.Spec.Image = strings.TrimSpace(f.FormValue("image"))
		if j.Spec.Image == "" {
			return nil, nil, errors.New("an image is required")
		}
		if !api.ValidImage(j.Spec.Image) {
			return nil, nil, fmt.Errorf("%q is not an image name (no leading \"-\", no spaces)", j.Spec.Image)
		}
		if c := strings.TrimSpace(f.FormValue("command")); c != "" {
			j.Spec.Entrypoint = []string{"/bin/sh", "-c"}
			j.Spec.Command = []string{c}
			j.Params["command"] = c
		}
		env, err := parseEnv(f.FormValue("env"))
		if err != nil {
			return nil, nil, err
		}
		j.Spec.Env = env
		j.Spec.GPU = f.FormValue("gpu") != ""
		j.Params["image"] = j.Spec.Image
		if j.Name == "" {
			j.Name = j.Spec.Image
		}
	default:
		return nil, nil, fmt.Errorf("unknown job kind %q", kind)
	}
	return j, inputs, nil
}

func parseEnv(text string) (map[string]string, error) {
	env := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" || strings.ContainsAny(k, " \t") {
			return nil, fmt.Errorf("environment line %q is not KEY=value", line)
		}
		env[k] = v
	}
	return env, nil
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len([]rune(s)) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
