// Release-only webpack config for the MySync extension.
//
// For local development you do NOT need this — the source tree under
// ./extension is already a loadable unpacked extension. Use this config
// only when producing minified zips for Web Store / AMO submission:
//
//   npm run build:chrome    -> ./dist-chrome
//   npm run build:firefox   -> ./dist-firefox
//
// Separate output directories per browser: the two builds must never
// share a dist/ (webpack clean would wipe the first build and both
// store zips would end up containing the second browser's files).
//
// The source has no ES modules / require() calls; scripts are global
// IIFEs loaded in a fixed order. Webpack's job is: bundle+minify each
// script at the exact path the manifests/pages reference, pick the
// right manifest, and copy static files. Shared scripts are entries
// (not copied raw) so popup/options/offscreen pages load minified
// shared code at the same ../../shared/*.js paths as in development.

const path = require('path');
const CopyWebpackPlugin = require('copy-webpack-plugin');

module.exports = (env, argv) => {
  const isProduction = argv.mode === 'production';
  const target = env?.target || 'chrome';
  const isFirefox = target === 'firefox';

  const entry = {
    'shared/logger': './shared/logger.js',
    'shared/policy': './shared/policy.js',
    'shared/api-client': './shared/api-client.js',
    'shared/storage': './shared/storage.js',
    'shared/quota-ui': './shared/quota-ui.js',
    'shared/tab-favicon': './shared/tab-favicon.js',
    'shared/tab-search': './shared/tab-search.js',
    // Background: one bundle in the same load order as the Firefox
    // manifest's background.scripts / Chrome's service-worker.js.
    'src/background/background': [
      './shared/logger.js',
      './shared/policy.js',
      './shared/api-client.js',
      './shared/storage.js',
      './src/background/sync-manager.js',
      './src/background/tab-manager.js',
      './src/background/bookmark-manager.js',
      './src/background/background.js'
    ],
    'src/popup/popup': './src/popup/popup.js',
    'src/options/options': './src/options/options.js'
  };
  // Offscreen document is Chrome-only; Firefox must not ship it.
  if (!isFirefox) {
    entry['src/offscreen/offscreen'] = './src/offscreen/offscreen.js';
  }

  const copyPatterns = [
    {
      from: isFirefox ? 'manifest.firefox.json' : 'manifest.chrome.json',
      to: 'manifest.json',
      transform: (content) => {
        const m = JSON.parse(content.toString());
        m.background = isFirefox
          ? { scripts: ['src/background/background.js'] }
          : { service_worker: 'src/background/background.js' };
        return JSON.stringify(m, null, 2) + '\n';
      }
    },
    { from: 'src/popup/popup.html', to: 'src/popup/popup.html' },
    { from: 'src/popup/popup.css', to: 'src/popup/popup.css' },
    { from: 'src/options/options.html', to: 'src/options/options.html' },
    { from: 'src/options/options.css', to: 'src/options/options.css' },
    // Only the PNG icons the manifests/pages reference; icon.svg is a
    // source asset and is not shipped.
    { from: 'icons/icon-16.png', to: 'icons/icon-16.png' },
    { from: 'icons/icon-32.png', to: 'icons/icon-32.png' },
    { from: 'icons/icon-48.png', to: 'icons/icon-48.png' },
    { from: 'icons/icon-128.png', to: 'icons/icon-128.png' }
  ];
  if (!isFirefox) {
    copyPatterns.push({
      from: 'src/offscreen/offscreen.html',
      to: 'src/offscreen/offscreen.html'
    });
  }

  return {
    entry,
    output: {
      path: path.resolve(__dirname, isFirefox ? 'dist-firefox' : 'dist-chrome'),
      filename: '[name].js',
      clean: true
    },
    mode: isProduction ? 'production' : 'development',
    devtool: isProduction ? false : 'inline-source-map',
    plugins: [new CopyWebpackPlugin({ patterns: copyPatterns })],
    optimization: {
      minimize: isProduction,
      splitChunks: false
    },
    experiments: {
      outputModule: false
    },
    // Chrome 116+ / Firefox 140+ (manifest minimums) support far more
    // than es2020; keep the target conservative for minifier output.
    target: ['web', 'es2020']
  };
};
