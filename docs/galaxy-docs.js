// Shared behavior for the Galaxy docs sites, such as tables on a phone
// and the product switcher. The source is galaxy-docs.js in
// galaxy-io/docs, published to the CDN by that repo. Mintlify only runs
// scripts that live in this folder, so this file loads the shared one.
(function () {
  var src = "https://cdn.getgalaxy.io/docs-theme/v1.js";
  if (document.querySelector('script[src="' + src + '"]')) return;
  var script = document.createElement("script");
  script.src = src;
  script.async = true;
  document.head.appendChild(script);
})();
