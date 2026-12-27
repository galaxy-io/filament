// Long API paths in resource tables wrap at a slash instead of in the
// middle of a word. A <wbr> after each slash gives the browser a place to
// break and adds nothing to the text, so a copied path is unchanged.
(function () {
  function mark() {
    var codes = document.querySelectorAll("#content .gx-table-fit td code:not([data-gx-breaks])");
    for (var i = 0; i < codes.length; i++) {
      var code = codes[i];
      code.setAttribute("data-gx-breaks", "");
      var value = code.textContent;
      if (code.childElementCount > 0 || value.length < 24 || value.indexOf("/") === -1) continue;
      var parts = value.split(/(?<=[/?&])/);
      code.textContent = "";
      for (var j = 0; j < parts.length; j++) {
        if (j > 0) code.appendChild(document.createElement("wbr"));
        code.appendChild(document.createTextNode(parts[j]));
      }
    }
  }

  var queued = false;
  function queue() {
    if (queued) return;
    queued = true;
    setTimeout(function () {
      queued = false;
      mark();
    }, 150);
  }

  function start() {
    new MutationObserver(queue).observe(document.documentElement, { childList: true, subtree: true });
    queue();
  }

  if (document.readyState === "complete") start();
  else window.addEventListener("load", start);
})();
