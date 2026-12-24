import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:http/http.dart' as http;

/// Typed API client for the member app, talking to the edge gateway
/// (/api/v1/* per api/openapi.yaml). Tenant scoping uses the X-Tenant-ID
/// header (openapi security scheme `tenantHeader`); when the gateway issues
/// a bearer token it is attached as `Authorization: Bearer <token>` — the app
/// never sends X-Actor headers directly.
///
/// Error mapping (consistent across all calls):
///   * 401              -> SessionExpiredException (forces re-login)
///   * 422              -> ValidationException with per-field errors
///   * socket/timeout   -> OfflineException (caller may serve cached data)
///   * everything else  -> ApiException with the envelope code/message
///
/// Idempotent GETs are retried with exponential backoff on network errors
/// and 5xx responses; mutations are never retried.
class ApiClient {
  final String baseUrl;
  final String tenantId;
  final http.Client _http;

  /// Bearer token issued by the gateway (may be null pre-login in this
  /// deployment, where member endpoints are tenant-scoped).
  String? bearerToken;

  /// Invoked when any call returns 401 — the app forces re-login.
  void Function()? onUnauthorized;

  /// Retry policy for idempotent GETs (tests set maxRetries to 0).
  int maxRetries;
  Duration retryBaseDelay;

  ApiClient({
    required this.baseUrl,
    required this.tenantId,
    http.Client? client,
    this.bearerToken,
    this.onUnauthorized,
    this.maxRetries = 2,
    this.retryBaseDelay = const Duration(milliseconds: 200),
  }) : _http = client ?? http.Client();

  Map<String, String> get _headers => {
        'Content-Type': 'application/json',
        'X-Tenant-ID': tenantId,
        if (bearerToken != null && bearerToken!.isNotEmpty)
          'Authorization': 'Bearer $bearerToken',
      };

  // ---- errors -------------------------------------------------------------

  Never _throwFor(http.Response res) {
    if (res.statusCode == 401) {
      onUnauthorized?.call();
      throw SessionExpiredException(_envelopeMessage(res));
    }
    if (res.statusCode == 422) {
      throw ValidationException(_envelopeMessage(res), _fieldErrors(res));
    }
    throw ApiException(
        res.statusCode, _envelopeCode(res), _envelopeMessage(res));
  }

  static String _envelopeMessage(http.Response res) {
    try {
      final body = jsonDecode(res.body);
      if (body is Map && body['error'] is String) {
        return body['error'] as String;
      }
    } catch (_) {/* non-JSON body */}
    return res.body.isNotEmpty ? res.body : 'HTTP ${res.statusCode}';
  }

  static String _envelopeCode(http.Response res) {
    try {
      final body = jsonDecode(res.body);
      if (body is Map && body['code'] is String) return body['code'] as String;
    } catch (_) {/* non-JSON body */}
    return 'HTTP_${res.statusCode}';
  }

  static Map<String, String> _fieldErrors(http.Response res) {
    try {
      final body = jsonDecode(res.body);
      if (body is Map && body['fields'] is Map) {
        return (body['fields'] as Map).map((k, v) => MapEntry('$k', '$v'));
      }
    } catch (_) {/* no field breakdown */}
    return const {};
  }

  // ---- transport ----------------------------------------------------------

  Future<dynamic> _request(
    String method,
    String path, {
    Map<String, dynamic>? body,
    Map<String, String>? query,
  }) async {
    final uri = _uri(path, query);
    final idempotent = method == 'GET';
    final attempts = idempotent ? maxRetries + 1 : 1;
    Object? lastError;
    for (var attempt = 0; attempt < attempts; attempt++) {
      if (attempt > 0) {
        await Future.delayed(retryBaseDelay * (1 << (attempt - 1)));
      }
      try {
        final res = await _send(method, uri, body);
        if (res.statusCode >= 200 && res.statusCode < 300) {
          if (res.body.isEmpty) return null;
          return jsonDecode(res.body);
        }
        // Retry only idempotent requests on transient 5xx.
        if (idempotent && res.statusCode >= 500 && attempt < attempts - 1) {
          lastError = ApiException(res.statusCode, 'HTTP_${res.statusCode}',
              'server error ${res.statusCode}');
          continue;
        }
        _throwFor(res);
      } on SocketException catch (e) {
        lastError = OfflineException(e.message);
      } on HttpException catch (e) {
        lastError = OfflineException(e.message);
      } on TimeoutException {
        lastError = OfflineException('request timed out');
      } on http.ClientException catch (e) {
        lastError = OfflineException(e.message);
      }
      if (!idempotent) break;
    }
    throw lastError ?? OfflineException('network unreachable');
  }

  Future<http.Response> _send(
      String method, Uri uri, Map<String, dynamic>? body) {
    switch (method) {
      case 'POST':
        return _http
            .post(uri,
                headers: _headers, body: body == null ? null : jsonEncode(body))
            .timeout(const Duration(seconds: 20));
      case 'PUT':
        return _http
            .put(uri,
                headers: _headers, body: body == null ? null : jsonEncode(body))
            .timeout(const Duration(seconds: 20));
      default:
        return _http
            .get(uri, headers: _headers)
            .timeout(const Duration(seconds: 20));
    }
  }

  Uri _uri(String path, Map<String, String>? query) {
    final base = baseUrl.endsWith('/')
        ? baseUrl.substring(0, baseUrl.length - 1)
        : baseUrl;
    final raw = '$base$path';
    final uri = Uri.parse(raw);
    if (query == null || query.isEmpty) return uri;
    return uri.replace(queryParameters: {...uri.queryParameters, ...query});
  }

  Future<Map<String, dynamic>> _getMap(String path,
      [Map<String, String>? q]) async {
    final r = await _request('GET', path, query: q);
    return r is Map<String, dynamic> ? r : <String, dynamic>{'value': r};
  }

  Future<Map<String, dynamic>> _postMap(String path, Map<String, dynamic> body,
      [Map<String, String>? q]) async {
    final r = await _request('POST', path, body: body, query: q);
    return r is Map<String, dynamic> ? r : <String, dynamic>{'value': r};
  }

  // ---- onboarding & KYC (api/openapi.yaml: Onboarding & KYC) --------------

  /// POST /api/v1/members — create member profile; returns person_id.
  Future<Map<String, dynamic>> createMember(
      String fullName, String dob, String phone,
      {String? email, String? nin, String? bvn}) {
    return _postMap('/api/v1/members', {
      'full_name': fullName,
      'dob': dob,
      'phone': phone,
      if (email != null && email.isNotEmpty) 'email': email,
      if (nin != null && nin.isNotEmpty) 'nin': nin,
      if (bvn != null && bvn.isNotEmpty) 'bvn': bvn,
    });
  }

  /// POST /api/v1/kyc/nin/verify — NIN verification via NIMC aggregator.
  Future<Map<String, dynamic>> verifyNIN(
      String personId, String nin, String fullName, String dob) {
    return _postMap('/api/v1/kyc/nin/verify', {
      'person_id': personId,
      'nin': nin,
      'full_name': fullName,
      'dob': dob,
    });
  }

  /// POST /api/v1/kyc/bvn/verify — BVN validation via NIBSS.
  Future<Map<String, dynamic>> validateBVN(
      String personId, String bvn, String fullName, String dob, String phone) {
    return _postMap('/api/v1/kyc/bvn/verify', {
      'person_id': personId,
      'bvn': bvn,
      'full_name': fullName,
      'dob': dob,
      'phone': phone,
    });
  }

  /// POST /api/v1/kyc/liveness — selfie liveness + face-match job.
  Future<Map<String, dynamic>> submitLiveness(String personId, String selfieRef,
      {String kind = 'ENROLL'}) {
    return _postMap('/api/v1/kyc/liveness', {
      'person_id': personId,
      'kind': kind,
      'selfie_ref': selfieRef,
    });
  }

  /// POST /api/v1/members/{id}/rsa — open RSA; picks fund; PenCom PIN.
  Future<Map<String, dynamic>> openRSA(String personId, String fund) {
    return _postMap(
        '/api/v1/members/${Uri.encodeComponent(personId)}/rsa', {'fund': fund});
  }

  // ---- balance, contributions, statements ---------------------------------

  /// GET /api/v1/members/{id}/balance — RSA balance (integer kobo).
  Future<Balance> balance(String memberId) async {
    final r = await _getMap(
        '/api/v1/members/${Uri.encodeComponent(memberId)}/balance');
    return Balance.fromJson(r);
  }

  /// GET /api/v1/members/{id}/contributions — contribution history.
  Future<List<Contribution>> contributions(String memberId) async {
    final r = await _request('GET',
        '/api/v1/members/${Uri.encodeComponent(memberId)}/contributions');
    final list = r is List
        ? r
        : (r is Map
            ? (r['contributions'] ?? r['history'] ?? r['items'] ?? const [])
            : const []);
    return [
      for (final e in (list as List))
        if (e is Map<String, dynamic>) Contribution.fromJson(e),
    ];
  }

  /// GET /api/v1/members/{id}/statement — statement payload + verify code.
  Future<StatementPayload> statement(String memberId, {String? period}) async {
    final r = await _getMap(
      '/api/v1/members/${Uri.encodeComponent(memberId)}/statement',
      period == null ? null : {'period': period},
    );
    return StatementPayload.fromJson(r);
  }

  /// URL of the QR-verifiable statement PDF (GET /v1/members/{id}/statement.pdf).
  /// Fetch with the same headers as [statement] — the gateway requires the
  /// tenant header (and bearer token when issued).
  Uri statementPdfUri(String memberId) => _uri(
      '/api/v1/members/${Uri.encodeComponent(memberId)}/statement.pdf', null);

  /// Downloads the statement PDF bytes.
  Future<List<int>> statementPdf(String memberId) async {
    final res = await _http.get(statementPdfUri(memberId), headers: _headers);
    if (res.statusCode != 200) _throwFor(res);
    return res.bodyBytes;
  }

  /// POST /api/v1/statements/verify — HMAC round-trip verification.
  Future<bool> verifyStatement(
      String rsaId, String period, int closingKobo, String code) async {
    final r = await _postMap('/api/v1/statements/verify', {
      'rsa_id': rsaId,
      'period': period,
      'closing_kobo': closingKobo,
      'code': code,
    });
    return r['valid'] == true;
  }

  // ---- funds & glidepath ---------------------------------------------------

  /// GET /api/v1/funds/performance — unit prices + return bps per fund.
  Future<Map<String, FundPerf>> fundPerformance() async {
    final r = await _getMap('/api/v1/funds/performance');
    final perf = r['performance'];
    if (perf is Map<String, dynamic>) {
      return perf.map((k, v) =>
          MapEntry(k, FundPerf.fromJson((v as Map).cast<String, dynamic>())));
    }
    return {};
  }

  /// GET /api/v1/funds/{id}/nav — latest NAV for one fund.
  Future<Map<String, dynamic>> fundNav(String fundId) =>
      _getMap('/api/v1/funds/${Uri.encodeComponent(fundId)}/nav');

  /// GET /api/v1/glidepath/members?member_id=…
  Future<Map<String, dynamic>> glidepathGet(String memberId) =>
      _getMap('/api/v1/glidepath/members', {'member_id': memberId});

  /// POST /api/v1/glidepath/members — register into the lifecycle.
  Future<Map<String, dynamic>> glidepathRegister(
          String memberId, int ageYears, bool retired, bool aggressive) =>
      _postMap('/api/v1/glidepath/members', {
        'member_id': memberId,
        'age_years': ageYears,
        'retired': retired,
        'aggressive': aggressive,
      });

  /// POST /api/v1/glidepath/elect — elect a fund (age rules enforced).
  Future<Map<String, dynamic>> glidepathElect(String memberId, String fund) =>
      _postMap(
          '/api/v1/glidepath/elect', {'member_id': memberId, 'fund': fund});

  // ---- grow: projection, escalation, round-ups ------------------------------

  /// POST /api/v1/advisory/project — retirement adequacy projection.
  Future<Map<String, dynamic>> advisoryProject(Map<String, dynamic> input) =>
      _postMap('/api/v1/advisory/project', input);

  Future<Map<String, dynamic>> escalationRules(String memberId) =>
      _getMap('/api/v1/escalation/rules', {'member_id': memberId});

  Future<Map<String, dynamic>> escalationEnrol(
          String memberId, int baseRateBps, int stepBps, int maxBps) =>
      _postMap('/api/v1/escalation/rules', {
        'member_id': memberId,
        'base_rate_bps': baseRateBps,
        'step_bps': stepBps,
        'max_bps': maxBps,
      });

  Future<Map<String, dynamic>> escalationOptOut(
          String memberId, String reason) =>
      _postMap('/api/v1/escalation/optout',
          {'member_id': memberId, 'reason': reason});

  Future<Map<String, dynamic>> roundupWallet(String memberId) =>
      _getMap('/api/v1/roundup/wallets', {'member_id': memberId});

  Future<Map<String, dynamic>> roundupOpen(
          String memberId, int stepKobo, int monthlyCapKobo) =>
      _postMap('/api/v1/roundup/wallets', {
        'member_id': memberId,
        'step_kobo': stepKobo,
        'monthly_cap_kobo': monthlyCapKobo,
      });

  // ---- claims (fast-track pack) ---------------------------------------------

  /// POST /api/v1/claimsfast/packs — open the completeness pack for an RSA.
  Future<Map<String, dynamic>> claimsOpen(String rsaId) =>
      _postMap('/api/v1/claimsfast/packs', {'rsa_id': rsaId});

  /// POST /api/v1/claimsfast/complete — mark a checklist item complete.
  Future<Map<String, dynamic>> claimsComplete(String rsaId, String item) =>
      _postMap('/api/v1/claimsfast/complete', {'rsa_id': rsaId, 'item': item});

  /// POST /api/v1/claims — full benefit application.
  Future<Map<String, dynamic>> claimSubmit(
          String memberId, String type, Map<String, dynamic> details) =>
      _postMap(
          '/api/v1/claims', {'member_id': memberId, 'type': type, ...details});

  // ---- family: succession nominations ----------------------------------------

  Future<Map<String, dynamic>> successionGet(String memberId) =>
      _getMap('/api/v1/succession/nominations', {'member_id': memberId});

  Future<Map<String, dynamic>> successionNominate(
          String memberId, List<Map<String, dynamic>> beneficiaries) =>
      _postMap('/api/v1/succession/nominations',
          {'member_id': memberId, 'beneficiaries': beneficiaries});

  // ---- support: case management (member self-service) ------------------------

  Future<Map<String, dynamic>> myCases(String memberId) =>
      _getMap('/api/v1/members/${Uri.encodeComponent(memberId)}/cases');

  Future<Map<String, dynamic>> raiseCase(
          String memberId, String type, String subject, String description,
          {String channel = 'MOBILE'}) =>
      _postMap(
        '/api/v1/members/${Uri.encodeComponent(memberId)}/cases',
        {'type': type, 'subject': subject, 'description': description},
        {'channel': channel},
      );

  Future<Map<String, dynamic>> rateCase(String caseId, int score) => _postMap(
      '/api/v1/cases/${Uri.encodeComponent(caseId)}/csat', {'score': score});

  // ---- Wave 9: retirement journeys -------------------------------------------

  /// GET /api/v1/members/{id}/retirement-projection?monthly_contrib_kobo=&years=
  /// — "wetin my pension go be?": sustainable monthly draw + glide path.
  Future<RetirementProjection> retirementProjection(
      String memberId, int monthlyContribKobo, int years) async {
    final r = await _getMap(
      '/api/v1/members/${Uri.encodeComponent(memberId)}/retirement-projection',
      {'monthly_contrib_kobo': '$monthlyContribKobo', 'years': '$years'},
    );
    return RetirementProjection.fromJson(r);
  }

  /// GET /api/v1/members/{id}/retirement-view — one retirement view:
  /// naira RSA + FCY dollars (never converted) + legacy + NSITF credit.
  Future<RetirementView> retirementView(String memberId) async {
    final r = await _getMap(
        '/api/v1/members/${Uri.encodeComponent(memberId)}/retirement-view');
    return RetirementView.fromJson(r);
  }

  /// GET /api/v1/transfers/{id}/tracking — transfer milestone timeline.
  Future<TransferTracking> transferTracking(String transferId) async {
    final r = await _getMap(
        '/api/v1/transfers/${Uri.encodeComponent(transferId)}/tracking');
    return TransferTracking.fromJson(r);
  }

  /// POST /api/v1/contributions/instant — PPP top-up via Paystack card,
  /// OPay USSD or NIP bank transfer. Mutations are never retried.
  Future<InstantContributionResult> instantContribution(
      String memberId, int amountKobo, String rail) async {
    final r = await _postMap('/api/v1/contributions/instant', {
      'member_id': memberId,
      'amount_kobo': amountKobo,
      'rail': rail,
    });
    return InstantContributionResult.fromJson(r);
  }

  /// GET /api/v1/members/{id}/fcy/balance — Fund VII USD account (all
  /// integer cents; dollars are NEVER converted to naira).
  Future<FcyBalance> fcyBalance(String memberId) async {
    final r = await _getMap(
        '/api/v1/members/${Uri.encodeComponent(memberId)}/fcy/balance');
    return FcyBalance.fromJson(r);
  }

  // ---- updates: news feed -----------------------------------------------------

  /// GET /api/v1/news — published articles, optionally category-filtered.
  Future<List<Article>> newsFeed({String? category}) async {
    final r = await _getMap('/api/v1/news',
        category == null || category.isEmpty ? null : {'category': category});
    final list = r['articles'];
    if (list is! List) return [];
    return [
      for (final e in list)
        if (e is Map<String, dynamic>) Article.fromJson(e),
    ]..sort((a, b) => (b.pinned ? 1 : 0) - (a.pinned ? 1 : 0));
  }
}

// ---- errors ----------------------------------------------------------------

class ApiException implements Exception {
  final int statusCode;
  final String code;
  final String message;
  ApiException(this.statusCode, this.code, this.message);
  @override
  String toString() => message;
}

/// 401 — token rejected/expired; the app must force re-login.
class SessionExpiredException extends ApiException {
  SessionExpiredException(String message) : super(401, 'AUTH_INVALID', message);
}

/// 422 — field-level validation errors from the server.
class ValidationException extends ApiException {
  final Map<String, String> fieldErrors;
  ValidationException(String message, this.fieldErrors)
      : super(422, 'VALIDATION', message);
}

/// Network unreachable / timeout — callers may serve cached data.
class OfflineException extends ApiException {
  OfflineException(String message) : super(0, 'OFFLINE', message);
}

// ---- models ------------------------------------------------------------------

/// Money is integer kobo end-to-end; format at the edge only.
String formatNaira(int kobo) {
  final naira = kobo / 100;
  final s = naira.toStringAsFixed(2);
  final parts = s.split('.');
  final intPart =
      parts[0].replaceAllMapped(RegExp(r'\B(?=(\d{3})+(?!\d))'), (m) => ',');
  return '₦$intPart.${parts[1]}';
}

/// formatUsd renders integer cents as $ currency. FCY balances are NEVER
/// converted to naira — the diaspora member's dollar account is shown as-is.
String formatUsd(int cents) {
  final dollars = cents / 100;
  final s = dollars.toStringAsFixed(2);
  final parts = s.split('.');
  final intPart =
      parts[0].replaceAllMapped(RegExp(r'\B(?=(\d{3})+(?!\d))'), (m) => ',');
  return '\$$intPart.${parts[1]}';
}

class Balance {
  final String memberId;
  final int balanceKobo;
  const Balance({required this.memberId, required this.balanceKobo});
  factory Balance.fromJson(Map<String, dynamic> j) => Balance(
        memberId: '${j['member_id'] ?? j['rsa_id'] ?? ''}',
        balanceKobo: (j['balance_kobo'] as num?)?.toInt() ?? 0,
      );
}

class Contribution {
  final String date;
  final String description;
  final int amountKobo;
  final int? balanceKobo;
  const Contribution({
    required this.date,
    required this.description,
    required this.amountKobo,
    this.balanceKobo,
  });
  factory Contribution.fromJson(Map<String, dynamic> j) => Contribution(
        date: '${j['date'] ?? j['posted_at'] ?? j['period'] ?? ''}',
        description: '${j['description'] ?? j['narration'] ?? 'Contribution'}',
        amountKobo: (j['amount_kobo'] as num?)?.toInt() ??
            (j['amount'] as num?)?.toInt() ??
            0,
        balanceKobo: (j['balance_kobo'] as num?)?.toInt(),
      );
}

class StatementTxn {
  final String date;
  final String description;
  final int amountKobo;
  final int balanceKobo;
  const StatementTxn({
    required this.date,
    required this.description,
    required this.amountKobo,
    required this.balanceKobo,
  });
  factory StatementTxn.fromJson(Map<String, dynamic> j) => StatementTxn(
        date: '${j['date'] ?? ''}',
        description: '${j['description'] ?? ''}',
        amountKobo: (j['amount_kobo'] as num?)?.toInt() ?? 0,
        balanceKobo: (j['balance_kobo'] as num?)?.toInt() ?? 0,
      );
}

class StatementHolding {
  final String fundId;
  final double units;
  const StatementHolding({required this.fundId, required this.units});
  factory StatementHolding.fromJson(Map<String, dynamic> j) => StatementHolding(
        fundId: '${j['fund_id'] ?? ''}',
        units: (j['units'] as num?)?.toDouble() ?? 0,
      );
}

class StatementPayload {
  final String id;
  final String memberName;
  final String rsaPin;
  final String period;
  final int openingKobo;
  final int closingKobo;
  final List<StatementHolding> holdings;
  final List<StatementTxn> transactions;
  final String verifyCode;
  final String generatedAt;

  const StatementPayload({
    required this.id,
    required this.memberName,
    required this.rsaPin,
    required this.period,
    required this.openingKobo,
    required this.closingKobo,
    required this.holdings,
    required this.transactions,
    required this.verifyCode,
    required this.generatedAt,
  });

  factory StatementPayload.fromJson(Map<String, dynamic> j) => StatementPayload(
        id: '${j['id'] ?? ''}',
        memberName: '${j['member_name'] ?? ''}',
        rsaPin: '${j['rsa_pin'] ?? ''}',
        period: '${j['period'] ?? ''}',
        openingKobo: (j['opening_kobo'] as num?)?.toInt() ?? 0,
        closingKobo: (j['closing_kobo'] as num?)?.toInt() ?? 0,
        holdings: [
          for (final h in (j['holdings'] as List?) ?? const [])
            if (h is Map<String, dynamic>) StatementHolding.fromJson(h),
        ],
        transactions: [
          for (final t in (j['transactions'] as List?) ?? const [])
            if (t is Map<String, dynamic>) StatementTxn.fromJson(t),
        ],
        verifyCode: '${j['verify_code'] ?? ''}',
        generatedAt: '${j['generated_at'] ?? ''}',
      );

  Map<String, dynamic> toJson() => {
        'id': id,
        'member_name': memberName,
        'rsa_pin': rsaPin,
        'period': period,
        'opening_kobo': openingKobo,
        'closing_kobo': closingKobo,
        'holdings': [
          for (final h in holdings) {'fund_id': h.fundId, 'units': h.units}
        ],
        'transactions': [
          for (final t in transactions)
            {
              'date': t.date,
              'description': t.description,
              'amount_kobo': t.amountKobo,
              'balance_kobo': t.balanceKobo,
            }
        ],
        'verify_code': verifyCode,
        'generated_at': generatedAt,
      };
}

class Article {
  final String id;
  final String title;
  final String body;
  final String category;
  final bool pinned;
  final String publishedAt;
  const Article({
    required this.id,
    required this.title,
    required this.body,
    required this.category,
    required this.pinned,
    required this.publishedAt,
  });
  factory Article.fromJson(Map<String, dynamic> j) => Article(
        id: '${j['id'] ?? ''}',
        title: '${j['title'] ?? ''}',
        body: '${j['body'] ?? ''}',
        category: '${j['category'] ?? ''}',
        pinned: j['pinned'] == true,
        publishedAt: '${j['published_at'] ?? ''}',
      );
}

// ---- Wave 9 models ----------------------------------------------------------

class ProjectionYear {
  final int year;
  final int age;
  final int balanceKobo;
  final int annualDrawKobo;
  const ProjectionYear({
    required this.year,
    required this.age,
    required this.balanceKobo,
    required this.annualDrawKobo,
  });
  factory ProjectionYear.fromJson(Map<String, dynamic> j) => ProjectionYear(
        year: (j['year'] as num?)?.toInt() ?? 0,
        age: (j['age'] as num?)?.toInt() ?? 0,
        balanceKobo: (j['balance_kobo'] as num?)?.toInt() ?? 0,
        annualDrawKobo: (j['annual_draw_kobo'] as num?)?.toInt() ?? 0,
      );
}

/// RetirementProjection answers "wetin my pension go be?" — estimates only,
/// no be promise.
class RetirementProjection {
  final int sustainableMonthlyKobo;
  final int depletionAge;
  final int realReturnBps;
  final int inflationBps;
  final int lifeExpectancyYears;
  final List<ProjectionYear> years;
  const RetirementProjection({
    required this.sustainableMonthlyKobo,
    required this.depletionAge,
    required this.realReturnBps,
    required this.inflationBps,
    required this.lifeExpectancyYears,
    required this.years,
  });
  factory RetirementProjection.fromJson(Map<String, dynamic> j) {
    final a = (j['assumptions'] as Map?)?.cast<String, dynamic>() ?? const {};
    return RetirementProjection(
      sustainableMonthlyKobo:
          (j['sustainable_monthly_kobo'] as num?)?.toInt() ?? 0,
      depletionAge: (j['depletion_age'] as num?)?.toInt() ?? 0,
      realReturnBps: (a['real_return_bps'] as num?)?.toInt() ?? 0,
      inflationBps: (a['inflation_bps'] as num?)?.toInt() ?? 0,
      lifeExpectancyYears: (a['life_expectancy_years'] as num?)?.toInt() ?? 0,
      years: [
        for (final y in (j['projection'] as List?) ?? const [])
          if (y is Map<String, dynamic>) ProjectionYear.fromJson(y),
      ],
    );
  }
}

class LegacyEntitlement {
  final String scheme;
  final int entitlementKobo;
  final String note;
  const LegacyEntitlement({
    required this.scheme,
    required this.entitlementKobo,
    required this.note,
  });
  factory LegacyEntitlement.fromJson(Map<String, dynamic> j) =>
      LegacyEntitlement(
        scheme: '${j['scheme'] ?? ''}',
        entitlementKobo: (j['entitlement_kobo'] as num?)?.toInt() ?? 0,
        note: '${j['note'] ?? ''}',
      );
}

/// RetirementView is the "one retirement view" — all the member's pension
/// money. The FCY leg is in USD cents and is NEVER folded into totalKobo.
class RetirementView {
  final int rsaBalanceKobo;
  final String fundId;
  final String fundName;
  final int? fcyCents;
  final String fcyCurrency;
  final List<LegacyEntitlement> legacy;
  final int nsitfKobo;
  final int totalKobo;
  final String totalNote;
  const RetirementView({
    required this.rsaBalanceKobo,
    required this.fundId,
    required this.fundName,
    required this.fcyCents,
    required this.fcyCurrency,
    required this.legacy,
    required this.nsitfKobo,
    required this.totalKobo,
    required this.totalNote,
  });
  factory RetirementView.fromJson(Map<String, dynamic> j) {
    final rsa = (j['rsa'] as Map?)?.cast<String, dynamic>() ?? const {};
    final fcy = (j['fcy'] as Map?)?.cast<String, dynamic>();
    return RetirementView(
      rsaBalanceKobo: (rsa['balance_kobo'] as num?)?.toInt() ?? 0,
      fundId: '${rsa['fund_id'] ?? ''}',
      fundName: '${rsa['fund_name'] ?? ''}',
      fcyCents: fcy == null ? null : (fcy['balance_cents'] as num?)?.toInt(),
      fcyCurrency: '${fcy?['currency'] ?? ''}',
      legacy: [
        for (final l in (j['legacy'] as List?) ?? const [])
          if (l is Map<String, dynamic>) LegacyEntitlement.fromJson(l),
      ],
      nsitfKobo: (j['nsitf_credit_kobo'] as num?)?.toInt() ?? 0,
      totalKobo: (j['total_kobo'] as num?)?.toInt() ?? 0,
      totalNote: '${j['total_note'] ?? ''}',
    );
  }
}

class TransferMilestone {
  final String at;
  final String status;
  final String note;
  const TransferMilestone({
    required this.at,
    required this.status,
    required this.note,
  });

  /// Go zero-time ("0001-01-01…") and empty both mean the milestone is
  /// still pending.
  bool get done => at.isNotEmpty && !at.startsWith('0001');
  factory TransferMilestone.fromJson(Map<String, dynamic> j) =>
      TransferMilestone(
        at: '${j['at'] ?? ''}',
        status: '${j['status'] ?? ''}',
        note: '${j['note'] ?? ''}',
      );
}

class TransferTracking {
  final String transferId;
  final String status;
  final String quarter;
  final String etd;
  final List<TransferMilestone> milestones;
  const TransferTracking({
    required this.transferId,
    required this.status,
    required this.quarter,
    required this.etd,
    required this.milestones,
  });
  factory TransferTracking.fromJson(Map<String, dynamic> j) => TransferTracking(
        transferId: '${j['transfer_id'] ?? ''}',
        status: '${j['status'] ?? ''}',
        quarter: '${j['quarter'] ?? ''}',
        etd: '${j['etd'] ?? ''}',
        milestones: [
          for (final m in (j['milestones'] as List?) ?? const [])
            if (m is Map<String, dynamic>) TransferMilestone.fromJson(m),
        ],
      );
}

/// InstantContributionResult: exactly one of authorizationUrl (Paystack),
/// ussdCode (OPay) or nipInstruction (bank transfer) is set. EFCC-reportable
/// at ₦5,000,000 and above. The backend renders nip_instruction as the
/// structured NIPInstruction object; [nipInstruction] flattens it to the
/// member-facing sentence (a plain string is tolerated too).
class InstantContributionResult {
  final String reference;
  final String rail;
  final String? authorizationUrl;
  final String? ussdCode;
  final String? nipInstruction;
  final String status;
  final bool efccReportable;
  const InstantContributionResult({
    required this.reference,
    required this.rail,
    this.authorizationUrl,
    this.ussdCode,
    this.nipInstruction,
    required this.status,
    required this.efccReportable,
  });

  static String? _parseNipInstruction(Object? v) {
    if (v == null) return null;
    if (v is String) return v;
    if (v is Map) {
      final m = v.cast<String, dynamic>();
      final name = '${m['account_name'] ?? ''}'.trim();
      final acct = '${m['account_number'] ?? ''}'.trim();
      final bank = '${m['bank_name'] ?? ''}'.trim();
      final session = '${m['session_id'] ?? ''}'.trim();
      final buf = StringBuffer('Transfer ');
      if (m['amount_kobo'] is num) {
        buf.write(formatNaira((m['amount_kobo'] as num).toInt()));
        buf.write(' ');
      }
      buf.write('to $name ($acct)');
      if (bank.isNotEmpty) buf.write(', $bank');
      if (session.isNotEmpty) buf.write(' — ref $session');
      return buf.toString();
    }
    return '$v';
  }

  factory InstantContributionResult.fromJson(Map<String, dynamic> j) =>
      InstantContributionResult(
        reference: '${j['reference'] ?? ''}',
        rail: '${j['rail'] ?? ''}',
        authorizationUrl: j['authorization_url'] as String?,
        ussdCode: j['ussd_code'] as String?,
        nipInstruction: _parseNipInstruction(j['nip_instruction']),
        status: '${j['status'] ?? ''}',
        efccReportable: j['efcc_reportable'] == true,
      );
}

/// FcyBalance is the diaspora member's Fund VII USD position (integer cents).
class FcyBalance {
  final int retirementCents;
  final int contingentCents;
  final int totalCents;
  final String currency;
  final String sourceType; // "NRNOA" | "DOMICILIARY"
  final int nfiuThresholdCents;
  const FcyBalance({
    required this.retirementCents,
    required this.contingentCents,
    required this.totalCents,
    required this.currency,
    required this.sourceType,
    required this.nfiuThresholdCents,
  });
  factory FcyBalance.fromJson(Map<String, dynamic> j) {
    final a = (j['account'] as Map?)?.cast<String, dynamic>() ?? const {};
    return FcyBalance(
      retirementCents: (a['retirement_cents'] as num?)?.toInt() ?? 0,
      contingentCents: (a['contingent_cents'] as num?)?.toInt() ?? 0,
      totalCents: (a['total_cents'] as num?)?.toInt() ??
          (j['ledger_balance_cents'] as num?)?.toInt() ??
          0,
      currency: '${a['currency'] ?? 'USD'}',
      sourceType: '${a['source_type'] ?? ''}',
      nfiuThresholdCents: (a['nfiu_threshold_cents'] as num?)?.toInt() ?? 0,
    );
  }
}

class FundPerf {
  final String fundId;
  final String asOf;
  final int unitPriceKobo;
  final int? return3mBps;
  final int? return6mBps;
  final int? return12mBps;
  final int? ytdBps;
  const FundPerf({
    required this.fundId,
    required this.asOf,
    required this.unitPriceKobo,
    this.return3mBps,
    this.return6mBps,
    this.return12mBps,
    this.ytdBps,
  });
  factory FundPerf.fromJson(Map<String, dynamic> j) => FundPerf(
        fundId: '${j['fund_id'] ?? ''}',
        asOf: '${j['as_of'] ?? ''}',
        unitPriceKobo: (j['unit_price_kobo'] as num?)?.toInt() ?? 0,
        return3mBps: (j['return_3m_bps'] as num?)?.toInt(),
        return6mBps: (j['return_6m_bps'] as num?)?.toInt(),
        return12mBps: (j['return_12m_bps'] as num?)?.toInt(),
        ytdBps: (j['ytd_bps'] as num?)?.toInt(),
      );
}
