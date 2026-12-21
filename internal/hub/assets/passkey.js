// quagent hub の WebAuthn 変換。ログイン (login.js) とパスキー登録 (app.js) で
// 共有する。go-webauthn は challenge や credential id をパディングなしの
// base64url でやり取りするため、ブラウザの ArrayBuffer との相互変換をここにまとめる。
// CSP でインライン script を使えないため外部ファイルにしている。
"use strict";

(function () {
  // base64url (パディングなし) を ArrayBuffer へ。
  function fromB64url(s) {
    let b64 = String(s).replace(/-/g, "+").replace(/_/g, "/");
    while (b64.length % 4) b64 += "=";
    const bin = atob(b64);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out.buffer;
  }

  // ArrayBuffer (または TypedArray) を base64url (パディングなし) へ。
  function toB64url(buf) {
    const bytes = new Uint8Array(buf);
    let bin = "";
    for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
    return btoa(bin).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  }

  // ログイン (login/begin) の応答を navigator.credentials.get() の publicKey へ。
  // go-webauthn の CredentialAssertion は {publicKey: {...}} で返る。
  function decodeRequestOptions(opts) {
    const out = Object.assign({}, opts);
    out.challenge = fromB64url(opts.challenge);
    if (opts.allowCredentials) {
      out.allowCredentials = opts.allowCredentials.map((c) =>
        Object.assign({}, c, { id: fromB64url(c.id) })
      );
    }
    return out;
  }

  // 登録 (register/begin) の応答を navigator.credentials.create() の publicKey へ。
  // go-webauthn の CredentialCreation は {publicKey: {...}} で返る。
  // challenge・user.id・excludeCredentials[].id が base64url なので ArrayBuffer にする。
  function decodeCreationOptions(opts) {
    const out = Object.assign({}, opts);
    out.challenge = fromB64url(opts.challenge);
    if (opts.user) {
      out.user = Object.assign({}, opts.user, { id: fromB64url(opts.user.id) });
    }
    if (opts.excludeCredentials) {
      out.excludeCredentials = opts.excludeCredentials.map((c) =>
        Object.assign({}, c, { id: fromB64url(c.id) })
      );
    }
    return out;
  }

  // navigator.credentials.get() の結果をログイン検証 (login/finish) の本文へ。
  function encodeAssertion(cred) {
    const r = cred.response;
    const response = {
      clientDataJSON: toB64url(r.clientDataJSON),
      authenticatorData: toB64url(r.authenticatorData),
      signature: toB64url(r.signature),
    };
    if (r.userHandle) response.userHandle = toB64url(r.userHandle);
    return {
      id: cred.id,
      rawId: toB64url(cred.rawId),
      type: cred.type,
      response: response,
    };
  }

  // navigator.credentials.create() の結果を登録検証 (register/finish) の本文へ。
  // go-webauthn の CredentialCreationResponse は id / rawId / type と
  // response (clientDataJSON / attestationObject / transports) を読む。
  function encodeAttestation(cred) {
    const r = cred.response;
    const response = {
      clientDataJSON: toB64url(r.clientDataJSON),
      attestationObject: toB64url(r.attestationObject),
    };
    // getTransports() は対応ブラウザだけが持つ。transports は任意項目。
    if (typeof r.getTransports === "function") {
      const transports = r.getTransports();
      if (transports && transports.length) response.transports = transports;
    }
    return {
      id: cred.id,
      rawId: toB64url(cred.rawId),
      type: cred.type,
      response: response,
    };
  }

  window.quagentPasskey = {
    fromB64url: fromB64url,
    toB64url: toB64url,
    decodeRequestOptions: decodeRequestOptions,
    decodeCreationOptions: decodeCreationOptions,
    encodeAssertion: encodeAssertion,
    encodeAttestation: encodeAttestation,
  };
})();
