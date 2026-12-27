"""Generate one portable offline browser demo. Usage: python3 cmd/recruitdemo/build.py out.html"""
import base64
import os
from pathlib import Path
import subprocess
import sys
import tempfile

here = Path(__file__).resolve().parent
if len(sys.argv) != 2:
    raise SystemExit("Specify a new output HTML path")
dest = Path(sys.argv[1]).resolve()
if dest.suffix != ".html" or dest == here/"index.html":
    raise SystemExit("Choose an output HTML outside the source template")
root = Path(subprocess.check_output(["go","env","GOROOT"],cwd=here,text=True).strip())
runtime = (root/"lib"/"wasm"/"wasm_exec.js").read_text(encoding="utf-8")
template = (here/"index.html").read_text(encoding="utf-8")
assert template.count("<!--GO_RUNTIME-->") == 1
with tempfile.TemporaryDirectory() as tmp:
    wasm = Path(tmp)/"demo.wasm"
    subprocess.run(["go","build","-trimpath","-buildvcs=false","-ldflags=-s -w","-o",str(wasm),"."],
        env=dict(os.environ, GOOS="js", GOARCH="wasm", GOPROXY="off"),cwd=here,check=True)
    data = base64.b64encode(wasm.read_bytes()).decode("ascii")
script = """<script>
(function(){
  async function start(){
    const go = new Go();
    const bytes = Uint8Array.from(atob('__WASM__'), c=>c.charCodeAt(0));
    const {instance} = await WebAssembly.instantiate(bytes, go.importObject);
    await go.run(instance);
  }
  start().catch(()=>{document.getElementById('loading').textContent='ブラウザでWebAssemblyを有効にしてから、もう一度開いてください。'});
})();
</script>""".replace("__WASM__", data)
dest.parent.mkdir(parents=True,exist_ok=True)
dest.write_text(template.replace("<!--GO_RUNTIME-->","<script>\n"+runtime+"\n</script>"+script),encoding="utf-8")
print(dest)
