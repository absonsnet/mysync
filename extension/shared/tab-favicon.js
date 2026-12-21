// Resolve tab row favicons from the stored URL only.
//
// There is deliberately no third-party icon-service fallback: sending every
// synced hostname to an outside service would leak the user's browsing
// history to it. A missing/invalid stored favicon renders a local
// placeholder instead. Stored values are validated (https: or data:image/,
// length-capped) before use as an <img src>.
/* global MySyncPolicy */
(function (globalScope) {
  const PLACEHOLDER =
    'data:image/svg+xml,' +
    encodeURIComponent(
      '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 16 16"><rect width="16" height="16" fill="%23ccc"/></svg>'
    );

  const sanitize =
    (globalScope.MySyncPolicy && globalScope.MySyncPolicy.sanitizeFaviconUrl) ||
    (() => '');

  function tabFaviconSrc(storedUrl, pageUrl) {
    void pageUrl; // never derived from the page host; see header comment
    return sanitize(storedUrl) || PLACEHOLDER;
  }

  /**
   * @param {HTMLImageElement} img
   * @param {string} [storedUrl]
   * @param {string} [pageUrl]
   */
  function bindTabFaviconImg(img, storedUrl, pageUrl) {
    img.referrerPolicy = 'no-referrer';
    img.loading = 'lazy';
    img.src = tabFaviconSrc(storedUrl, pageUrl);
    img.onerror = () => {
      img.onerror = null;
      img.src = PLACEHOLDER;
    };
  }

  globalScope.tabFaviconSrc = tabFaviconSrc;
  globalScope.bindTabFaviconImg = bindTabFaviconImg;
})(typeof self !== 'undefined' ? self : window);
