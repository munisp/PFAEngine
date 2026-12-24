import 'package:flutter/material.dart';

import 'api/cache.dart';
import 'api/client.dart';
import 'screens/login.dart';
import 'screens/onboarding.dart';
import 'screens/shell.dart';
import 'session.dart';
import 'theme/tenant_theme.dart';

/// PFAEngine member app entry point.
/// Tenant branding is injected at build/runtime (PLT-14 white-label).
void main() {
  const tenantId = String.fromEnvironment('TENANT_ID', defaultValue: 'demo-pfa');
  const apiBase =
      String.fromEnvironment('API_BASE', defaultValue: 'http://localhost:8080');
  runApp(PFAApp(
    tenantId: tenantId,
    apiBase: apiBase,
    tenantTheme: TenantTheme.demo(),
    sessionStore: SecureSessionStore(),
    cacheStore: SecureCacheStore(),
  ));
}

/// Root widget: auth gate → (login | onboarding) → tabbed main shell.
class PFAApp extends StatefulWidget {
  final String tenantId;
  final String apiBase;
  final TenantTheme tenantTheme;
  final SessionStore sessionStore;
  final CacheStore cacheStore;

  /// Test hook: pre-built API client (e.g. backed by a mock HTTP client).
  final ApiClient? apiOverride;

  PFAApp({
    super.key,
    required this.tenantId,
    required this.apiBase,
    required this.tenantTheme,
    SessionStore? sessionStore,
    CacheStore? cacheStore,
    this.apiOverride,
  })  : sessionStore = sessionStore ?? const _NullSessionStore(),
        cacheStore = cacheStore ?? MemoryCacheStore();

  @override
  State<PFAApp> createState() => _PFAAppState();
}

class _NullSessionStore implements SessionStore {
  const _NullSessionStore();
  @override
  Future<Session?> read() async => null;
  @override
  Future<void> write(Session session) async {}
  @override
  Future<void> clear() async {}
}

class _PFAAppState extends State<PFAApp> {
  Session? _session;
  bool _loading = true;
  bool _showOnboarding = false;
  late final ApiClient _api;

  @override
  void initState() {
    super.initState();
    _api = widget.apiOverride ??
        ApiClient(baseUrl: widget.apiBase, tenantId: widget.tenantId);
    _api.onUnauthorized = _forceReLogin;
    _restore();
  }

  Future<void> _restore() async {
    final s = await widget.sessionStore.read();
    if (!mounted) return;
    setState(() {
      _session = s;
      _api.bearerToken = s?.token;
      _loading = false;
    });
  }

  Future<void> _onSession(Session s) async {
    await widget.sessionStore.write(s);
    if (!mounted) return;
    setState(() {
      _session = s;
      _api.bearerToken = s.token;
      _showOnboarding = false;
    });
  }

  Future<void> _signOut() async {
    await widget.sessionStore.clear();
    await widget.cacheStore.clear();
    if (!mounted) return;
    setState(() {
      _session = null;
      _api.bearerToken = null;
      _showOnboarding = false;
    });
  }

  /// 401 anywhere in the app → drop the session and force re-login.
  void _forceReLogin() {
    if (_session == null || !mounted) return;
    _signOut();
  }

  @override
  Widget build(BuildContext context) {
    return MaterialApp(
      title: widget.tenantTheme.appName,
      theme: widget.tenantTheme.materialTheme(),
      home: _loading
          ? const Scaffold(body: Center(child: CircularProgressIndicator()))
          : _session == null
              ? (_showOnboarding
                  ? OnboardingScreen(
                      api: _api,
                      tenantId: widget.tenantId,
                      onComplete: _onSession,
                      onBack: () => setState(() => _showOnboarding = false),
                    )
                  : LoginScreen(
                      api: _api,
                      tenantId: widget.tenantId,
                      onSession: _onSession,
                      onOnboard: () => setState(() => _showOnboarding = true),
                    ))
              : MainShell(
                  api: _api,
                  session: _session!,
                  cache: widget.cacheStore,
                  onSignOut: _signOut,
                ),
    );
  }
}
