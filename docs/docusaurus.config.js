// @ts-check
// See: https://docusaurus.io/docs/api/docusaurus-config

// One code theme for both modes: every colour is a CSS variable, set per mode in src/css/custom.css.
const codeTheme = {
  plain: { color: 'var(--code-ink)', backgroundColor: 'var(--code-bg)' },
  styles: [
    { types: ['comment', 'prolog', 'doctype', 'cdata'], style: { color: 'var(--code-comment)', fontStyle: 'italic' } },
    { types: ['keyword', 'selector', 'atrule', 'important'], style: { color: 'var(--code-keyword)', fontWeight: 500 } },
    { types: ['string', 'char', 'attr-value', 'inserted', 'regex', 'url'], style: { color: 'var(--code-string)' } },
    { types: ['number', 'boolean', 'constant', 'symbol'], style: { color: 'var(--code-number)' } },
    { types: ['property', 'attr-name', 'tag', 'key', 'variable', 'function', 'builtin', 'class-name'], style: { color: 'var(--code-name)' } },
    { types: ['punctuation', 'operator'], style: { color: 'var(--code-punct)' } },
    { types: ['deleted'], style: { color: 'var(--code-deleted)' } },
  ],
};

/** @type {import('@docusaurus/types').Config} */
const config = {
  title: 'podcd',
  tagline: 'A Git-driven reconciler for Linux workloads.',
  favicon: 'podcd-favicon.svg',

  // v4 turns on the Rspack-based "Faster" build, hence @docusaurus/faster in package.json.
  future: {
    v4: true,
    faster: true,
  },

  // GitHub Pages: https://podcd.github.io/podcd/
  url: 'https://podcd.github.io',
  baseUrl: '/podcd/',
  organizationName: 'podcd',
  projectName: 'podcd',

  // The repository's assets/ (logo set) is served at the site root next to static/.
  staticDirectories: ['static', '../assets'],

  onBrokenLinks: 'throw',
  onBrokenAnchors: 'throw',

  i18n: {
    defaultLocale: 'en',
    locales: ['en'],
  },

  presets: [
    [
      'classic',
      /** @type {import('@docusaurus/preset-classic').Options} */
      ({
        docs: {
          sidebarPath: require.resolve('./sidebars.js'),
          // The docs are the site: no landing page in front of them.
          routeBasePath: '/',
          editUrl: 'https://github.com/podcd/podcd/edit/main/docs/',
          // docs/ tracks main. A release cuts a snapshot with
          // `npm run docusaurus docs:version <x.y>`, which lands in
          // versioned_docs/ and shows up in the version dropdown.
          lastVersion: 'current',
          versions: {
            current: { label: 'main' },
          },
        },
        blog: false,
        theme: {
          customCss: './src/css/custom.css',
        },
      }),
    ],
  ],

  themes: [
    '@docusaurus/theme-mermaid',
    [
      require.resolve('@easyops-cn/docusaurus-search-local'),
      /** @type {import("@easyops-cn/docusaurus-search-local").PluginOptions} */
      ({
        hashed: true,
        docsDir: 'docs',
        language: ['en'],
        indexDocs: true,
        indexBlog: false,
        indexPages: false,
        docsRouteBasePath: '/',
        searchResultLimits: 10,
        searchBarShortcut: true,
        removeDefaultStemmer: true,
        searchBarShortcutHint: true,
        highlightSearchTermsOnTargetPage: true,
      }),
    ],
  ],

  markdown: {
    mermaid: true,
    hooks: {
      onBrokenMarkdownLinks: 'throw',
    },
  },

  themeConfig:
    /** @type {import('@docusaurus/preset-classic').ThemeConfig} */
    ({
      image: 'podcd-tile-dark-512.png',
      colorMode: {
        defaultMode: 'dark',
        disableSwitch: false,
        respectPrefersColorScheme: true,
      },
      docs: {
        sidebar: {
          hideable: true,
        },
      },
      navbar: {
        title: 'podcd',
        logo: {
          alt: 'podcd',
          src: 'podcd-mark-on-light.svg',
          srcDark: 'podcd-mark-on-dark.svg',
          width: 28,
          height: 28,
        },
        items: [
          {
            type: 'docsVersionDropdown',
            position: 'right',
            dropdownActiveClassDisabled: true,
          },
          {
            href: 'https://github.com/podcd/podcd',
            label: 'GitHub',
            position: 'right',
          },
        ],
      },
      footer: {
        style: 'light',
        links: [
          {
            title: 'Project',
            items: [
              { label: 'Source code', href: 'https://github.com/podcd/podcd' },
              { label: 'Releases', href: 'https://github.com/podcd/podcd/releases' },
              { label: 'Issues', href: 'https://github.com/podcd/podcd/issues' },
            ],
          },
          {
            title: 'Examples',
            items: [
              { label: 'podcd-gitops', href: 'https://github.com/podcd/podcd-gitops' },
              { label: 'multi-env', href: 'https://github.com/podcd/podcd-gitops/tree/main/multi-env' },
            ],
          },
          {
            title: 'Community',
            items: [
              { label: 'Contributing', to: 'community/contribution' },
              { label: 'Security', to: 'community/security' },
            ],
          },
        ],
        copyright: `© ${new Date().getFullYear()} podcd authors. MIT License.`,
      },
      mermaid: {
        theme: { light: 'neutral', dark: 'dark' },
        options: { fontFamily: 'Inter, ui-sans-serif, system-ui, sans-serif' },
      },
      prism: {
        theme: codeTheme,
        darkTheme: codeTheme,
        additionalLanguages: ['bash', 'ini', 'diff'],
      },
    }),
};

export default config;
