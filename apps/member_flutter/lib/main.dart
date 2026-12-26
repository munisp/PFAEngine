import 'package:flutter/material.dart';

import 'api/cache.dart';
import 'api/client.dart';
import 'screens/login.dart';
import 'screens/onboarding.dart';
import 'screens/shell.dart';
import 'security/bio_gate.dart';
import 'security/local_auth_gate.dart';
import 'session.dart';
import 'settings.dart';
import 'theme.dart';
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
    settingsStore: SecureSettingsStore(),
    // Plugin-backed biometric gate (see lib/security/bio_gate.dart for the
    // seam; swap to `const NoOpBioGate()` to build without local_auth).
    bioGate: LocalAuthBioGate(),
  ));
}

/// Root widget: auth gate → (login | onboarding) → tabbed main shell,
/// with the optional biometric lock in front of the signed-in shell.
class PFAApp extends StatefulWidget {
  final String tenantId;
  final String apiBase;
  final TenantTheme tenantTheme;
  final SessionStore sessionStore;
  final CacheStore cacheStore;
  final SettingsStore settingsStore;
  final BioGate bioGate;

  /// Test hook: pre-built API client (e.g. backed by a mock HTTP client).
  final ApiClient? apiOverride;

  PFAApp({
    super.key,
    required this.tenantId,
    required this.apiBase,
    required this.tenantTheme,
    SessionStore? sessionStore,
    CacheStore? cacheStore,
    SettingsStore? settingsStore,
    BioGate? bioGate,
    this.apiOverride,
  })  : sessionStore = sessionStore ?? const _NullSessionStore(),
        cacheStore = cacheStore ?? MemoryCacheStore(),
        settingsStore = settingsStore ?? MemorySettingsStore(),
        bioGate = bioGate ?? const NoOpBioGate();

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

class _PFAAppState extends State<PFAApp> with WidgetsBindingObserver {
  Session? _session;
  bool _loading = true;
  bool _showOnboarding = false;
  bool _locked = false;
  late final ApiClient _api;
  late final AppSettings _settings;

  @override
  void initState() {
    super.initState();
    WidgetsBinding.instance.addObserver(this);
    _api = widget.apiOverride ??
        ApiClient(baseUrl: widget.apiBase, tenantId: widget.tenantId);
    _api.onUnauthorized = _forceReLogin;
    _settings = AppSettings(widget.settingsStore);
    _restore();
  }

  @override
  void dispose() {
    WidgetsBinding.instance.removeObserver(this);
    super.dispose();
  }

  /// Re-lock when the app comes back to the foreground.
  @override
  void didChangeAppLifecycleState(AppLifecycleState state) {
    if (state == AppLifecycleState.resumed) _maybeLock();
  }

  Future<void> _restore() async {
    await _settings.load();
    final s = await widget.sessionStore.read();
    if (!mounted) return;
    setState(() {
      _session = s;
      _api.bearerToken = s?.token;
      _loading = false;
    });
    await _maybeLock();
  }

  /// Biometric lock decision (pure rule lives in security/bio_gate.dart):
  /// lock only when the member opted in, has a session, and the device
  /// can actually authenticate — otherwise never trap the member out.
  Future<void> _maybeLock() async {
    if (_session == null || _locked || !_settings.biometricLockEnabled) {
      return;
    }
    final can = await widget.bioGate.canAuthenticate();
    if (!mounted) return;
    if (shouldRequireLock(enabled: true, canAuthenticate: can)) {
      setState(() => _locked = true);
    }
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
      _locked = false;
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
      darkTheme: widget.tenantTheme.materialDarkTheme(),
      themeMode: ThemeMode.system,
      // Clamp OS text scaling to the accessible range (see theme.dart) so
      // larger text never clips fixed-height rows.
      builder: (context, child) => clampTextScaler(
          context, child ?? const SizedBox.shrink()),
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
              : _locked
                  ? BiometricLockScreen(
                      gate: widget.bioGate,
                      onUnlocked: () => setState(() => _locked = false),
                      onSignOut: _signOut,
                    )
                  : MainShell(
                      api: _api,
                      session: _session!,
                      cache: widget.cacheStore,
                      settings: _settings,
                      bioGate: widget.bioGate,
                      onSignOut: _signOut,
                    ),
    );
  }
}
