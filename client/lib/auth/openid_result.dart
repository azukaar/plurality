/// The result of an OpenID sign-in step, sent to the server's
/// POST /auth/openid/exchange to obtain a Plurality JWT.
///
/// The two platforms produce different shapes because they complete the OAuth
/// flow differently:
///   - Native (io) runs the Authorization Code + PKCE flow itself (loopback
///     redirect) and exchanges the code locally, so it fills [idToken] /
///     [accessToken].
///   - Web cannot exchange the code in the browser reliably — the provider's
///     token endpoint usually isn't CORS-enabled — so it returns the
///     authorization [code] / [codeVerifier] / [redirectUri] and lets the
///     server perform the PKCE token exchange. (Web cannot use the OAuth
///     implicit flow because providers like Ory forbid the implicit grant.)
///
/// [refreshToken] is native-only and is not kept by the client: it is handed to
/// the server, which redeems it now and then to confirm the provider still
/// vouches for this sign-in. On web the server gets it from the exchange itself.
typedef OpenIDResult = ({
  String? idToken,
  String? accessToken,
  String? refreshToken,
  String? code,
  String? codeVerifier,
  String? redirectUri,
});

/// The scopes to ask the provider for. `offline_access` is what yields the
/// refresh token the server re-checks the sign-in with; it is only requested
/// when the provider advertises it, because some reject scopes they don't know.
List<String> openIDScopes(List<String>? supported) => [
      'openid',
      'email',
      'profile',
      if (supported?.contains('offline_access') ?? false) 'offline_access',
    ];
