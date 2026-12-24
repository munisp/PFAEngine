import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:http/http.dart' as http;
import 'package:http/testing.dart';

import 'package:pfaengine_member/api/client.dart';

ApiClient clientWith(MockClient mock,
        {void Function()? onUnauthorized, int maxRetries = 0}) =>
    ApiClient(
      baseUrl: 'http://gateway.test',
      tenantId: 'demo-pfa',
      client: mock,
      bearerToken: 'tok-123',
      onUnauthorized: onUnauthorized,
      maxRetries: maxRetries,
      retryBaseDelay: Duration.zero,
    );

void main() {
  group('transport', () {
    test('sends tenant + bearer headers and parses balance', () async {
      late http.Request captured;
      final api = clientWith(MockClient((req) async {
        captured = req;
        expect(req.url.path, '/api/v1/members/m-1/balance');
        return http.Response(
            jsonEncode({'member_id': 'm-1', 'balance_kobo': 123456}), 200,
            headers: {'content-type': 'application/json'});
      }));
      final bal = await api.balance('m-1');
      expect(bal.memberId, 'm-1');
      expect(bal.balanceKobo, 123456);
      expect(captured.headers['X-Tenant-ID'], 'demo-pfa');
      expect(captured.headers['Authorization'], 'Bearer tok-123');
    });

    test('401 maps to SessionExpiredException and notifies', () async {
      var notified = 0;
      final api = clientWith(
        MockClient((req) async => http.Response(
            jsonEncode({'error': 'token expired', 'code': 'AUTH_INVALID'}),
            401)),
        onUnauthorized: () => notified++,
      );
      await expectLater(
          api.balance('m-1'), throwsA(isA<SessionExpiredException>()));
      expect(notified, greaterThan(0));
    });

    test('422 maps to ValidationException with field errors', () async {
      final api = clientWith(MockClient((req) async => http.Response(
          jsonEncode({
            'error': 'validation failed',
            'code': 'VALIDATION',
            'fields': {'nin': 'must be 11 digits'},
          }),
          422)));
      try {
        await api.verifyNIN('p-1', '123', 'Ada', '1990-01-01');
        fail('expected ValidationException');
      } on ValidationException catch (e) {
        expect(e.fieldErrors['nin'], 'must be 11 digits');
      }
    });

    test('network error maps to OfflineException; GET is retried', () async {
      var calls = 0;
      final api = clientWith(
        MockClient((req) async {
          calls++;
          throw http.ClientException('connection refused');
        }),
        maxRetries: 2,
      );
      await expectLater(api.balance('m-1'), throwsA(isA<OfflineException>()));
      expect(calls, 3); // initial + 2 retries
    });

    test('POST is never retried', () async {
      var calls = 0;
      final api = clientWith(MockClient((req) async {
        calls++;
        throw http.ClientException('boom');
      }));
      await expectLater(
          api.claimsOpen('rsa-1'), throwsA(isA<OfflineException>()));
      expect(calls, 1);
    });

    test('GET retries through a transient 500', () async {
      var calls = 0;
      final api = clientWith(
        MockClient((req) async {
          calls++;
          if (calls == 1) return http.Response('oops', 500);
          return http.Response(jsonEncode({'articles': []}), 200);
        }),
        maxRetries: 1,
      );
      final articles = await api.newsFeed();
      expect(articles, isEmpty);
      expect(calls, 2);
    });
  });

  group('wave 9: retirement journeys', () {
    test('retirementProjection sends kobo + years and parses the glide path',
        () async {
      late http.Request captured;
      final api = clientWith(MockClient((req) async {
        captured = req;
        return http.Response(
            jsonEncode({
              'sustainable_monthly_kobo': 15230000,
              'depletion_age': 85,
              'assumptions': {
                'real_return_bps': 300,
                'inflation_bps': 1500,
                'life_expectancy_years': 85,
              },
              'projection': [
                {
                  'year': 2045,
                  'age': 60,
                  'balance_kobo': 4000000000,
                  'annual_draw_kobo': 182760000,
                }
              ],
            }),
            200);
      }));
      final p = await api.retirementProjection('m-1', 2500000, 20);
      expect(captured.url.path, '/api/v1/members/m-1/retirement-projection');
      expect(captured.url.queryParameters['monthly_contrib_kobo'], '2500000');
      expect(captured.url.queryParameters['years'], '20');
      expect(p.sustainableMonthlyKobo, 15230000);
      expect(p.inflationBps, 1500);
      expect(p.years.single.age, 60);
      expect(p.years.single.balanceKobo, 4000000000);
    });

    test('retirementView parses legs; null fcy stays null', () async {
      final api = clientWith(MockClient((req) async {
        return http.Response(
            jsonEncode({
              'rsa': {
                'balance_kobo': 987650,
                'fund_id': 'II',
                'fund_name': 'Fund II',
              },
              'fcy': null,
              'legacy': [
                {
                  'scheme': 'Legacy DB',
                  'entitlement_kobo': 45000000,
                  'note': 'pre-2004',
                }
              ],
              'nsitf_credit_kobo': 150000,
              'total_kobo': 46137650,
              'total_note': 'naira legs only',
            }),
            200);
      }));
      final v = await api.retirementView('m-1');
      expect(v.rsaBalanceKobo, 987650);
      expect(v.fcyCents, isNull);
      expect(v.legacy.single.entitlementKobo, 45000000);
      expect(v.nsitfKobo, 150000);
      expect(v.totalKobo, 46137650);
    });

    test('transferTracking parses the milestone timeline', () async {
      final api = clientWith(MockClient((req) async {
        expect(req.url.path, '/api/v1/transfers/tr-9/tracking');
        return http.Response(
            jsonEncode({
              'transfer_id': 'tr-9',
              'status': 'IN_PROGRESS',
              'quarter': '2026Q1',
              'etd': '2026-03-31',
              'milestones': [
                {
                  'at': '2025-12-01T09:00:00Z',
                  'status': 'REQUESTED',
                  'note': 'member initiated',
                },
                // Go zero-time — still pending.
                {'at': '0001-01-01T00:00:00Z', 'status': 'SETTLED', 'note': ''},
              ],
            }),
            200);
      }));
      final t = await api.transferTracking('tr-9');
      expect(t.quarter, '2026Q1');
      expect(t.milestones, hasLength(2));
      expect(t.milestones.first.done, isTrue);
      expect(t.milestones.last.done, isFalse);
    });

    test('instantContribution posts kobo + rail and parses the result',
        () async {
      late http.Request captured;
      final api = clientWith(MockClient((req) async {
        captured = req;
        return http.Response(
            jsonEncode({
              'reference': 'ref-123',
              'rail': 'nip',
              // The real backend sends the structured NIPInstruction.
              'nip_instruction': {
                'bank_name': 'Providus Bank',
                'bank_code': '101',
                'account_number': '0123456789',
                'account_name': 'PFAEngine Collections',
                'amount_kobo': 500000000,
                'session_id': 'sess-ref-123',
              },
              'status': 'pending',
              'efcc_reportable': true,
            }),
            200);
      }));
      final r = await api.instantContribution('m-1', 500000000, 'nip');
      expect(captured.method, 'POST');
      final body = jsonDecode(captured.body) as Map<String, dynamic>;
      expect(body, {
        'member_id': 'm-1',
        'amount_kobo': 500000000,
        'rail': 'nip',
      });
      expect(r.nipInstruction, contains('0123456789'));
      expect(r.nipInstruction, contains('sess-ref-123'));
      expect(r.nipInstruction, contains('Providus Bank'));
      expect(r.efccReportable, isTrue);
      expect(r.authorizationUrl, isNull);
    });

    test('fcyBalance parses the Fund VII account view', () async {
      final api = clientWith(MockClient((req) async {
        expect(req.url.path, '/api/v1/members/m-1/fcy/balance');
        return http.Response(
            jsonEncode({
              'account': {
                'member_id': 'm-1',
                'currency': 'USD',
                'retirement_cents': 72000,
                'contingent_cents': 48050,
                'total_cents': 120050,
                'source_type': 'NRNOA',
                'nfiu_threshold_cents': 1000000,
              },
              'ledger_balance_cents': 120050,
            }),
            200);
      }));
      final b = await api.fcyBalance('m-1');
      expect(b.totalCents, 120050);
      expect(b.sourceType, 'NRNOA');
      expect(b.nfiuThresholdCents, 1000000);
    });

    test('formatUsd renders integer cents as dollars', () {
      expect(formatUsd(120050), '\$1,200.50');
      expect(formatUsd(0), '\$0.00');
    });
  });

  group('models', () {
    test('statement payload round-trips', () {
      final json = {
        'id': 'st-1',
        'member_name': 'Ada',
        'rsa_pin': 'PEN1',
        'period': '2025Q4',
        'opening_kobo': 100000,
        'closing_kobo': 150000,
        'holdings': [
          {'fund_id': 'Fund II', 'units': 42.5}
        ],
        'transactions': [
          {
            'date': '2025-11-15',
            'description': 'Nov contribution',
            'amount_kobo': 50000,
            'balance_kobo': 150000,
          }
        ],
        'verify_code': 'abc123',
        'generated_at': '2025-12-01T00:00:00Z',
      };
      final s = StatementPayload.fromJson(json);
      expect(s.closingKobo, 150000);
      expect(s.holdings.single.fundId, 'Fund II');
      expect(s.transactions.single.amountKobo, 50000);
      expect(StatementPayload.fromJson(s.toJson()).verifyCode, 'abc123');
    });

    test('newsFeed sorts pinned first', () async {
      final api = clientWith(MockClient((req) async => http.Response(
          jsonEncode({
            'articles': [
              {'id': '1', 'title': 'normal', 'pinned': false},
              {'id': '2', 'title': 'pinned', 'pinned': true},
            ]
          }),
          200)));
      final articles = await api.newsFeed();
      expect(articles.first.id, '2');
    });

    test('fundPerformance parses the map', () async {
      final api = clientWith(MockClient((req) async => http.Response(
          jsonEncode({
            'performance': {
              'II': {
                'fund_id': 'II',
                'as_of': '2025-12-01',
                'unit_price_kobo': 345,
                'return_12m_bps': 1123,
              }
            }
          }),
          200)));
      final perf = await api.fundPerformance();
      expect(perf['II']!.unitPriceKobo, 345);
      expect(perf['II']!.return12mBps, 1123);
    });

    test('formatNaira renders kobo with grouping', () {
      expect(formatNaira(0), '₦0.00');
      expect(formatNaira(5), '₦0.05');
      expect(formatNaira(123456789), '₦1,234,567.89');
    });
  });
}
