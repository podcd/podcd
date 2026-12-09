// Overview: Git repository, fetched by the agent on each host, reconciled into podman. Colours come from the site's CSS roles.
export default function OverviewDiagram() {
  return (
    <figure className="diagram">
      <svg viewBox="0 0 800 280" role="img" aria-labelledby="overview-title">
        <title id="overview-title">
          The podcd agent on each host fetches the Git repository and reconciles app-1 and app-2 in podman.
        </title>
        <defs>
          <marker id="overview-arrow" viewBox="0 0 8 8" refX="7" refY="4" markerWidth="8" markerHeight="8" orient="auto">
            <path d="M0 0 L8 4 L0 8 Z" className="dg-head" />
          </marker>
        </defs>

        <rect x="16" y="70" width="240" height="140" rx="2" className="dg-frame" />
        <text x="32" y="94" className="dg-label">git.yourcompany.com</text>
        <rect x="32" y="110" width="208" height="48" rx="2" className="dg-box" />
        <text x="136" y="139" textAnchor="middle" className="dg-name">your-org/podcd-gitops.git</text>
        <path d="M107 184 H118 M128 184 H138" className="dg-ink" />
        <circle cx="102" cy="184" r="5" className="dg-ink" />
        <circle cx="123" cy="184" r="5" className="dg-ink" />
        <rect x="138" y="177" width="14" height="14" rx="2" className="dg-work" />

        <rect x="318" y="28" width="460" height="232" rx="2" className="dg-frame" />
        <rect x="310" y="20" width="460" height="232" rx="2" className="dg-frame dg-front" />
        <text x="326" y="44" className="dg-label dg-mono">vm-{'{dev,prd}'}</text>

        <path d="M256 134 H352" className="dg-line" markerEnd="url(#overview-arrow)" />
        <text x="304" y="124" textAnchor="middle" className="dg-label">fetch</text>

        <rect x="356" y="110" width="120" height="48" rx="2" className="dg-box dg-agent" />
        <text x="416" y="139" textAnchor="middle" className="dg-name dg-strong">podcd</text>

        <path d="M476 134 H546 V118 H580 M546 134 V182 H580" className="dg-line" />
        <path d="M576 118 H580" className="dg-line" markerEnd="url(#overview-arrow)" />
        <path d="M576 182 H580" className="dg-line" markerEnd="url(#overview-arrow)" />
        <text x="511" y="126" textAnchor="middle" className="dg-label">reconcile</text>

        <rect x="566" y="58" width="190" height="170" rx="2" className="dg-frame" />
        <text x="582" y="82" className="dg-label">podman</text>
        <rect x="584" y="96" width="156" height="44" rx="2" className="dg-box" />
        <rect x="598" y="111" width="14" height="14" rx="2" className="dg-work" />
        <text x="624" y="123" className="dg-name">app-1</text>
        <rect x="584" y="160" width="156" height="44" rx="2" className="dg-box" />
        <rect x="598" y="175" width="14" height="14" rx="2" className="dg-work" />
        <text x="624" y="187" className="dg-name">app-2</text>
      </svg>
    </figure>
  );
}
