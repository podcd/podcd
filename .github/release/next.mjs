// Works out the next version from the commits since the last release tag; tags and publishes nothing.
// Writes version=<x.y.z> to $GITHUB_OUTPUT; writes nothing when no release is due.
import { execFileSync } from "node:child_process";
import { appendFileSync } from "node:fs";
import { analyzeCommits } from "@semantic-release/commit-analyzer";

const git = (...args) => execFileSync("git", args, { encoding: "utf8" }).trim();

const last = git("tag", "--list", "v*", "--merged", "HEAD", "--sort=-v:refname")
  .split("\n")
  .find((tag) => /^v\d+\.\d+\.\d+$/.test(tag));
const commits = git("log", "--format=%H%x1f%B%x1e", last ? `${last}..HEAD` : "HEAD")
  .split("\x1e")
  .map((entry) => entry.trim())
  .filter(Boolean)
  .map((entry) => {
    const [hash, message] = entry.split("\x1f");
    return { hash, message };
  });

const type = await analyzeCommits({}, { commits, logger: console, cwd: process.cwd() });
if (type) {
  const [major, minor, patch] = last ? last.slice(1).split(".").map(Number) : [];
  const next = !last
    ? "1.0.0"
    : { major: `${major + 1}.0.0`, minor: `${major}.${minor + 1}.0`, patch: `${major}.${minor}.${patch + 1}` }[type];
  appendFileSync(process.env.GITHUB_OUTPUT, `version=${next}\n`);
}
