// Passkeys (WebAuthn) — issue #391.
//
// The server owns every security decision: the challenge, the origin check, the
// signature check, the clone guard. This file only carries bytes between the
// authenticator and the server, and it never decides whether a credential is
// good.
//
// Two flows are wired here:
//   [data-passkey-login]  on the login page: discoverable "Sign in with a passkey"
//   #passkey-add-form     on Settings -> Security: register a new passkey
(function () {
  "use strict";

  var LOGIN_ERRORS = {
    passkey_failed: "That passkey could not be verified. Try again, or use another sign-in method.",
    passkey_off: "Passkey sign-in is turned off for this instance.",
    not_available: "Passkeys are not configured on this instance."
  };
  var REGISTER_ERRORS = {
    passkey_failed: "That passkey could not be added. Try again.",
    passkey_exists: "That authenticator is already registered to your account.",
    not_available: "Passkeys are not configured on this instance."
  };

  function csrfToken() {
    var meta = document.querySelector('meta[name="csrf-token"]');
    return meta ? meta.getAttribute("content") || "" : "";
  }

  function b64urlToBuffer(value) {
    var s = String(value || "").replace(/-/g, "+").replace(/_/g, "/");
    while (s.length % 4 !== 0) {
      s += "=";
    }
    var binary = window.atob(s);
    var bytes = new Uint8Array(binary.length);
    for (var i = 0; i < binary.length; i++) {
      bytes[i] = binary.charCodeAt(i);
    }
    return bytes.buffer;
  }

  function bufferToB64url(buffer) {
    if (!buffer) {
      return "";
    }
    var bytes = new Uint8Array(buffer);
    var binary = "";
    for (var i = 0; i < bytes.length; i++) {
      binary += String.fromCharCode(bytes[i]);
    }
    return window.btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  }

  function sameOrigin(path) {
    // Only ever navigate to a path this origin produced; the server already
    // sanitises it, and this makes a bad value inert rather than a redirect.
    var url = new URL(path, window.location.origin);
    return url.origin === window.location.origin ? url.pathname + url.search : "/";
  }

  function postJSON(url, payload) {
    return fetch(url, {
      method: "POST",
      credentials: "same-origin",
      headers: {
        "Content-Type": "application/json",
        "X-CSRF-Token": csrfToken()
      },
      body: JSON.stringify(payload || {})
    }).then(function (response) {
      return response.json().catch(function () {
        return {};
      }).then(function (body) {
        return { status: response.status, body: body || {} };
      });
    });
  }

  function requestOptions(publicKey) {
    var options = {
      challenge: b64urlToBuffer(publicKey.challenge),
      timeout: publicKey.timeout,
      rpId: publicKey.rpId,
      userVerification: publicKey.userVerification
    };
    if (publicKey.allowCredentials && publicKey.allowCredentials.length) {
      options.allowCredentials = publicKey.allowCredentials.map(function (c) {
        return { id: b64urlToBuffer(c.id), type: c.type, transports: c.transports };
      });
    }
    return options;
  }

  function creationOptions(publicKey) {
    var user = publicKey.user || {};
    var options = {
      challenge: b64urlToBuffer(publicKey.challenge),
      rp: publicKey.rp,
      user: { id: b64urlToBuffer(user.id), name: user.name, displayName: user.displayName },
      pubKeyCredParams: publicKey.pubKeyCredParams,
      timeout: publicKey.timeout,
      attestation: publicKey.attestation,
      authenticatorSelection: publicKey.authenticatorSelection
    };
    if (publicKey.excludeCredentials && publicKey.excludeCredentials.length) {
      options.excludeCredentials = publicKey.excludeCredentials.map(function (c) {
        return { id: b64urlToBuffer(c.id), type: c.type, transports: c.transports };
      });
    }
    return options;
  }

  function serialiseCredential(credential, isRegistration) {
    var response = credential.response || {};
    var payload = {
      id: credential.id,
      rawId: bufferToB64url(credential.rawId),
      type: credential.type,
      clientExtensionResults: credential.getClientExtensionResults ? credential.getClientExtensionResults() : {}
    };
    if (isRegistration) {
      payload.attestationObject = bufferToB64url(response.attestationObject);
      payload.clientDataJSON = bufferToB64url(response.clientDataJSON);
      var transports = typeof response.getTransports === "function" ? response.getTransports() : [];
      payload.transports = transports || [];
      payload.response = {
        clientDataJSON: payload.clientDataJSON,
        attestationObject: payload.attestationObject,
        transports: payload.transports
      };
    } else {
      payload.response = {
        clientDataJSON: bufferToB64url(response.clientDataJSON),
        authenticatorData: bufferToB64url(response.authenticatorData),
        signature: bufferToB64url(response.signature),
        userHandle: response.userHandle ? bufferToB64url(response.userHandle) : null
      };
    }
    return payload;
  }

  function isCancellation(err) {
    return err && (err.name === "NotAllowedError" || err.name === "AbortError");
  }

  function wireLogin() {
    var container = document.querySelector("[data-passkey-login]");
    var button = document.getElementById("passkey-sign-in-button");
    var status = document.getElementById("passkey-login-status");
    if (!container || !button) {
      return;
    }
    if (!window.PublicKeyCredential || !navigator.credentials) {
      button.hidden = true;
      if (status) {
        status.textContent = "This browser cannot use passkeys. Use another sign-in method.";
      }
      return;
    }

    button.addEventListener("click", function () {
      var next = container.getAttribute("data-next") || "/";
      button.disabled = true;
      if (status) {
        status.textContent = "Waiting for your authenticator…";
      }

      postJSON("/auth/passkey/begin?next=" + encodeURIComponent(next), {})
        .then(function (result) {
          if (result.status !== 200 || !result.body.publicKey) {
            throw { code: (result.body && result.body.error) || "passkey_failed" };
          }
          return navigator.credentials.get({ publicKey: requestOptions(result.body.publicKey) });
        })
        .then(function (credential) {
          return postJSON("/auth/passkey/finish", serialiseCredential(credential, false));
        })
        .then(function (result) {
          if (result.status === 200 && result.body.redirect) {
            window.location.assign(sameOrigin(result.body.redirect));
            return;
          }
          if (status) {
            status.textContent = LOGIN_ERRORS[result.body.error] || LOGIN_ERRORS.passkey_failed;
          }
          button.disabled = false;
        })
        .catch(function (err) {
          if (status) {
            status.textContent = isCancellation(err)
              ? "Passkey sign-in was cancelled."
              : LOGIN_ERRORS[(err && err.code) || ""] || LOGIN_ERRORS.passkey_failed;
          }
          button.disabled = false;
        });
    });
  }

  function wireRegistration() {
    var form = document.getElementById("passkey-add-form");
    if (!form) {
      return;
    }
    var labelInput = document.getElementById("passkey-new-label");
    var button = document.getElementById("passkey-add-button");
    var status = document.getElementById("passkey-add-status");

    if (!window.PublicKeyCredential || !navigator.credentials) {
      if (button) {
        button.disabled = true;
      }
      if (status) {
        status.textContent = "This browser cannot add a passkey.";
      }
      return;
    }

    form.addEventListener("submit", function (event) {
      event.preventDefault();
      button.disabled = true;
      if (status) {
        status.textContent = "Waiting for your authenticator…";
      }

      postJSON("/settings/security/passkeys/begin", { label: labelInput ? labelInput.value : "" })
        .then(function (result) {
          if (result.status !== 200 || !result.body.publicKey) {
            throw { code: (result.body && result.body.error) || "passkey_failed" };
          }
          return navigator.credentials.create({ publicKey: creationOptions(result.body.publicKey) });
        })
        .then(function (credential) {
          return postJSON("/settings/security/passkeys/finish", serialiseCredential(credential, true));
        })
        .then(function (result) {
          if (result.status === 200 && result.body.redirect) {
            window.location.assign(sameOrigin(result.body.redirect));
            return;
          }
          if (status) {
            status.textContent = REGISTER_ERRORS[result.body.error] || REGISTER_ERRORS.passkey_failed;
          }
          button.disabled = false;
        })
        .catch(function (err) {
          if (status) {
            status.textContent = isCancellation(err)
              ? "Adding a passkey was cancelled."
              : REGISTER_ERRORS[(err && err.code) || ""] || REGISTER_ERRORS.passkey_failed;
          }
          button.disabled = false;
        });
    });
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", function () {
      wireLogin();
      wireRegistration();
    });
  } else {
    wireLogin();
    wireRegistration();
  }
})();
