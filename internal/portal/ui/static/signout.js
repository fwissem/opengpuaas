// The sign-out page (internal/portal/signout.go): end the OpenShift OAuth
// server's login session, so that the next login asks for a password, then
// go on to the oauth-proxy's sign-out, which ends its session and opens the
// OpenShift login page. The OAuth server's logout endpoint takes only POST;
// its answer is opaque here (no-cors) and only the cookie it clears matters.
// The page's Content-Security-Policy lets it reach only that endpoint's
// origin, whose URL the portal renders from its configuration. Without the
// URL there is nothing to do here: the page's refresh goes on after a few
// seconds, so that its warning can be read.
//
// When the logout endpoint redirects (to the console, its only allowed
// target), the browser blocks the redirected request and reports a
// Content-Security-Policy violation for connect-src. That is expected: the
// cookie of the logout answer is applied before the redirect is followed.
// Do not widen connect-src to silence it. redirect: "manual" is not used:
// that every browser accepts it with mode "no-cors" and still applies the
// cookie is not verified, a refusal would mean no request at all, and the
// violation is harmless.
(function () {
  "use strict";
  var next = "/oauth/sign_out";
  var gone = false;
  function proceed() {
    if (!gone) {
      gone = true;
      window.location.replace(next);
    }
  }
  var el = document.getElementById("signout");
  var logout = el ? el.getAttribute("data-logout") : "";
  if (!logout) {
    return;
  }
  if (typeof window.fetch !== "function") {
    proceed();
    return;
  }
  // An OAuth server that does not answer does not keep the user here.
  window.setTimeout(proceed, 3000);
  window.fetch(logout, { method: "POST", mode: "no-cors", credentials: "include", cache: "no-store" }).then(proceed, proceed);
})();
