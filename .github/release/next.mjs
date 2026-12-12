// Works out the next version as a dry run: tags and publishes nothing.
// Writes version=<x.y.z> to $GITHUB_OUTPUT; writes nothing when no release is due.
import { appendFileSync } from "node:fs";
import semanticRelease from "semantic-release";

const result = await semanticRelease({ dryRun: true, ci: false, repositoryUrl: process.env.REPOSITORY_URL });
if (result && result.nextRelease) {
  appendFileSync(process.env.GITHUB_OUTPUT, `version=${result.nextRelease.version}\n`);
}
