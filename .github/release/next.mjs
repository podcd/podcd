// Works out the next version and its release notes, as a dry run: tags and publishes nothing.
// Writes version=<x.y.z> to $GITHUB_OUTPUT and the notes to $NOTES_FILE; writes nothing when no release is due.
import { appendFileSync, writeFileSync } from "node:fs";
import semanticRelease from "semantic-release";

const result = await semanticRelease({ dryRun: true, ci: false, repositoryUrl: process.env.REPOSITORY_URL });
if (result && result.nextRelease) {
  writeFileSync(process.env.NOTES_FILE, result.nextRelease.notes ?? "");
  appendFileSync(process.env.GITHUB_OUTPUT, `version=${result.nextRelease.version}\n`);
}
