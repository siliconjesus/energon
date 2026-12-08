"""Text-to-image for energon jobs.

Reads /in/prompt.txt (and optional /in/negative.txt), writes PNGs to /out.
Settings come from the environment: MODEL, STEPS, WIDTH, HEIGHT, GUIDANCE,
SEED, COUNT. Models download once into /cache/huggingface (HF_HOME); set
HF_TOKEN in the job's environment for gated models.
"""
import json
import os
import random
import sys
import time

import torch
from diffusers import AutoPipelineForText2Image

DEFAULT_MODEL = "stabilityai/sdxl-turbo"
# Sensible defaults for fast distilled models; others get the pipeline's own.
TURBO = {"steps": 4, "guidance": 0.0, "size": 512}


def env_int(name, default=None):
    v = os.environ.get(name, "").strip()
    return int(v) if v else default


def env_float(name, default=None):
    v = os.environ.get(name, "").strip()
    return float(v) if v else default


def read(path):
    try:
        with open(path, encoding="utf-8") as f:
            return f.read().strip()
    except FileNotFoundError:
        return ""


def main():
    prompt = read("/in/prompt.txt")
    if not prompt:
        sys.exit("no prompt in /in/prompt.txt")
    negative = read("/in/negative.txt") or None
    model = os.environ.get("MODEL", "").strip() or DEFAULT_MODEL
    turbo = "turbo" in model.lower() or "schnell" in model.lower()
    steps = env_int("STEPS", TURBO["steps"] if turbo else None)
    guidance = env_float("GUIDANCE", TURBO["guidance"] if turbo else None)
    size = TURBO["size"] if "sdxl-turbo" in model.lower() else None
    width = env_int("WIDTH", size)
    height = env_int("HEIGHT", size)
    count = max(1, min(env_int("COUNT", 1), 16))
    seed = env_int("SEED", random.randrange(2**31))

    if not torch.cuda.is_available():
        sys.exit("CUDA is not available in the container (is the job marked GPU, and the worker's gpu_args right?)")
    print(f"GPU: {torch.cuda.get_device_name(0)}; model {model}", flush=True)

    t0 = time.time()
    pipe = AutoPipelineForText2Image.from_pretrained(model, torch_dtype=torch.float16, variant="fp16", use_safetensors=True) \
        if "sdxl" in model.lower() or "stable-diffusion" in model.lower() \
        else AutoPipelineForText2Image.from_pretrained(model, torch_dtype=torch.bfloat16)
    free, total = torch.cuda.mem_get_info()
    if total < 20 * 2**30 and "flux" in model.lower():
        pipe.enable_model_cpu_offload()  # Flux needs offload on 16 GB cards
    else:
        pipe.to("cuda")
    print(f"loaded in {time.time() - t0:.1f}s", flush=True)

    kwargs = {"prompt": prompt}
    if negative:
        kwargs["negative_prompt"] = negative
    for k, v in (("num_inference_steps", steps), ("guidance_scale", guidance), ("width", width), ("height", height)):
        if v is not None:
            kwargs[k] = v

    meta = []
    for i in range(count):
        s = seed + i
        t1 = time.time()
        image = pipe(**kwargs, generator=torch.Generator("cuda").manual_seed(s)).images[0]
        name = f"image-{i + 1:02d}-seed{s}.png"
        image.save(os.path.join("/out", name))
        print(f"{name}: {time.time() - t1:.1f}s", flush=True)
        meta.append({"file": name, "seed": s})

    with open("/out/settings.json", "w", encoding="utf-8") as f:
        json.dump({"model": model, "prompt": prompt, "negative": negative, "steps": steps, "guidance": guidance,
                   "width": width, "height": height, "images": meta}, f, indent=2)


if __name__ == "__main__":
    main()
