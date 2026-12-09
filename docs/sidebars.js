// @ts-check

// Categories are plain section labels: no page of their own, never collapsed, so the whole map stays in view.
// Labels here are short nav names; each page keeps its full title.
const section = (label, items) => ({ type: 'category', label, collapsible: false, items });
const doc = (id, label) => ({ type: 'doc', id, label });

/** @type {import('@docusaurus/plugin-content-docs').SidebarsConfig} */
const sidebars = {
  docs: [
    section('Getting started', [doc('welcome', 'Welcome'), doc('overview', 'Overview'), doc('installation', 'Installation')]),
    section('Configuration', [
      doc('configuration/agent', 'Agent'),
      doc('configuration/model', 'Configuration model'),
      doc('configuration/networks', 'Networks'),
      doc('configuration/values', 'Values'),
      doc('configuration/secrets', 'Secrets'),
      doc('configuration/docker', 'Docker'),
    ]),
    section('Reference', [doc('reference/cli', 'CLI')]),
    section('Community', [doc('community/contribution', 'Contributing'), doc('community/security', 'Security')]),
  ],
};

export default sidebars;
