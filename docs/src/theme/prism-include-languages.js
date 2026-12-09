// Docusaurus's own loader (theme-classic), plus `podcd` as a known shell command and hyphenated long flags.
import siteConfig from '@generated/docusaurus.config';

export default function prismIncludeLanguages(PrismObject) {
  const {additionalLanguages} = siteConfig.themeConfig.prism;
  // Prism components register on window.Prism: mount prism-react-renderer's instance there while they load.
  const PrismBefore = globalThis.Prism;
  globalThis.Prism = PrismObject;
  additionalLanguages.forEach((lang) => {
    // eslint-disable-next-line global-require, import/no-dynamic-require
    require(`prismjs/components/prism-${lang}`);
  });
  delete globalThis.Prism;
  if (typeof PrismBefore !== 'undefined') {
    globalThis.Prism = PrismBefore;
  }

  PrismObject.languages.insertBefore('bash', 'function', {
    podcd: {pattern: /(^|[\s;|&]|[<>]\()podcd(?=$|[)\s;|&])/, lookbehind: true, alias: 'function'},
    // Prism's own flag pattern stops at a hyphen: --repo-url, --purge-state.
    'long-flag': {pattern: /(^|\s)--?\w[\w-]*(?==|\s|$)/m, lookbehind: true, alias: 'parameter'},
  });
}
