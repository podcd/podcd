// Secrets: a SecretStore points to Vault, an ExternalSecret names the key; the agent reads it and plays the Secret with the pod. Colours come from the site's CSS roles.
export default function SecretsDiagram() {
  return (
    <figure className="diagram">
      <svg viewBox="0 0 800 330" role="img" aria-labelledby="secrets-title">
        <title id="secrets-title">
          A SecretStore in Git points to the Vault server; an ExternalSecret names the key. The podcd agent fetches Git, reads the value from Vault, and podman runs the pod with the resulting Secret.
        </title>
        <defs>
          <marker id="secrets-arrow" viewBox="0 0 8 8" refX="7" refY="4" markerWidth="8" markerHeight="8" orient="auto">
            <path d="M0 0 L8 4 L0 8 Z" className="dg-head" />
          </marker>
        </defs>

        <rect x="16" y="20" width="240" height="176" rx="2" className="dg-frame" />
        <text x="32" y="44" className="dg-label">your-org/podcd-gitops.git</text>
        <rect x="44" y="58" width="196" height="34" rx="2" className="dg-box" />
        <text x="58" y="80" className="dg-name">kind: Pod</text>
        <rect x="44" y="102" width="196" height="34" rx="2" className="dg-box" />
        <text x="58" y="124" className="dg-name">kind: SecretStore</text>
        <rect x="44" y="146" width="196" height="34" rx="2" className="dg-box dg-agent" />
        <text x="58" y="168" className="dg-name">kind: ExternalSecret</text>

        <rect x="16" y="226" width="240" height="88" rx="2" className="dg-frame" />
        <text x="44" y="250" className="dg-label">vault.yourcompany.com</text>
        <rect x="44" y="264" width="196" height="34" rx="2" className="dg-box" />
        <text x="58" y="286" className="dg-name">secret/app/db</text>

        <path d="M44 119 H28 V226" className="dg-line dg-dash" markerEnd="url(#secrets-arrow)" />
        <text x="36" y="214" className="dg-label">server</text>
        <path d="M204 180 V264" className="dg-line dg-dash" markerEnd="url(#secrets-arrow)" />
        <text x="212" y="214" className="dg-label">key</text>

        <rect x="318" y="28" width="460" height="286" rx="2" className="dg-frame" />
        <rect x="310" y="20" width="460" height="286" rx="2" className="dg-frame dg-front" />
        <text x="326" y="44" className="dg-label dg-mono">vm-{'{dev,prd}'}</text>

        <path d="M256 108 H296 V152 H352" className="dg-line" markerEnd="url(#secrets-arrow)" />
        <text x="276" y="100" textAnchor="middle" className="dg-label">fetch</text>
        <path d="M240 281 H296 V184 H352" className="dg-line dg-dash" markerEnd="url(#secrets-arrow)" />
        <text x="276" y="273" textAnchor="middle" className="dg-label">read</text>

        <rect x="356" y="144" width="120" height="48" rx="2" className="dg-box dg-agent" />
        <text x="416" y="173" textAnchor="middle" className="dg-name dg-strong">podcd</text>

        <path d="M476 168 H546 V118 H580 M546 168 V230 H580" className="dg-line" />
        <path d="M576 118 H580" className="dg-line" markerEnd="url(#secrets-arrow)" />
        <path d="M576 230 H580" className="dg-line" markerEnd="url(#secrets-arrow)" />
        <text x="511" y="160" textAnchor="middle" className="dg-label">reconcile</text>

        <rect x="566" y="58" width="190" height="226" rx="2" className="dg-frame" />
        <text x="582" y="82" className="dg-label">podman</text>
        <rect x="584" y="96" width="156" height="44" rx="2" className="dg-box" />
        <rect x="598" y="111" width="14" height="14" rx="2" className="dg-work" />
        <text x="624" y="123" className="dg-name">app</text>
        <path d="M662 140 V208" className="dg-line dg-dash" />
        <text x="670" y="178" className="dg-label">uses</text>
        <rect x="584" y="208" width="156" height="44" rx="2" className="dg-box dg-agent" />
        <text x="600" y="235" className="dg-name">Secret</text>
      </svg>
    </figure>
  );
}
