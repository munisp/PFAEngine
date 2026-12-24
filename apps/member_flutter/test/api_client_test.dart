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
            jsonEncode({'member_id': 'm-1', 'balance_kobo': 123456}),
            200,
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
      await expectLater(api.balance('m-1'),
          throwsA(isA<SessionExpiredException>()));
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
      await expectLater(
          api.balance('m-1'), throwsA(isA<OfflineException>()));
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
