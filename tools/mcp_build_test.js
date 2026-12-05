// MCP build wiring test.
//
// Run: node tools/mcp_build_test.js [path/to/repo-root]
//
// Asserts, comment lines skipped:
//   - Dockerfile web-builder stage: COPY go.mod go.sum ./ comes before
//     RUN go mod download, which comes before a COPY line that names mcp.go
//   - go.mod requires github.com/modelcontextprotocol/go-sdk (any vX.Y.Z)
//   - .github/dependabot.yml has a package-ecosystem "gomod" block
//   - main.go registers /mcp in newMux with newMCPHandler()
//   - mcp.go exists
"use strict";
const fs = require("fs");
const path = require("path");

const CR = String.fromCharCode(13);
const LF = String.fromCharCode(10);

const root = process.argv[2] || path.join(__dirname, "..");

function read(rel) {
  const p = path.join(root, rel);
  if (!fs.existsSync(p)) return null;
  let s = fs.readFileSync(p, "utf8");
  if (s.charCodeAt(0) === 0xfeff) s = s.slice(1);
  return s.split(CR + LF).join(LF);
}

function code(s) {
  return s.split(LF).filter((l) => !l.trim().startsWith("#") && !l.trim().startsWith("//"));
}

let failed = 0;
function check(label, ok) {
  if (!ok) failed++;
  console.log((ok ? "PASS" : "FAIL") + "  " + label);
}

// Dockerfile: the web-builder stage only.
const docker = read("Dockerfile") || "";
const dl = code(docker);
const start = dl.findIndex((l) => /^FROM\s.+\sAS\s+web-builder\s*$/i.test(l.trim()));
check("Dockerfile has a web-builder stage", start >= 0);
let stage = [];
if (start >= 0) {
  const rest = dl.slice(start + 1);
  const end = rest.findIndex((l) => /^FROM\s/i.test(l.trim()));
  stage = (end >= 0 ? rest.slice(0, end) : rest).map((l) => l.trim().replace(/\s+/g, " "));
}
const iMod = stage.indexOf("COPY go.mod go.sum ./");
const iDl = stage.indexOf("RUN go mod download");
const iGo = stage.findIndex((l) => /^COPY\s/.test(l) && l.split(" ").includes("mcp.go"));
check("web-builder: COPY go.mod go.sum ./", iMod >= 0);
check("web-builder: RUN go mod download", iDl >= 0);
check("web-builder: a COPY line names mcp.go", iGo >= 0);
check("web-builder: go.mod go.sum before go mod download before mcp.go", iMod >= 0 && iDl > iMod && iGo > iDl);

// go.mod
const gomod = read("go.mod") || "";
const req = code(gomod).some((l) =>
  /^(require\s+)?github\.com\/modelcontextprotocol\/go-sdk\s+v\d+\.\d+\.\d+(\s|$)/.test(l.trim())
);
check("go.mod requires github.com/modelcontextprotocol/go-sdk (any vX.Y.Z)", req);

// dependabot.yml
const dep = read(path.join(".github", "dependabot.yml")) || "";
check(
  "dependabot.yml has a gomod block",
  code(dep).some((l) => /^-?\s*-?\s*package-ecosystem:\s*["']?gomod["']?\s*$/.test(l.trim()))
);

// main.go
const main = read("main.go") || "";
check(
  "main.go registers /mcp with newMCPHandler()",
  code(main).some((l) => l.trim() === 'mux.Handle("/mcp", newMCPHandler())')
);

// mcp.go
check("mcp.go exists", read("mcp.go") !== null);

if (failed > 0) {
  console.log(failed + " check(s) failed");
  process.exit(1);
}
console.log("all checks passed");
