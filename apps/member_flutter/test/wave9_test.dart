import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:http/http.dart' as http;
import 'package:http/testing.dart';

import 'package:pfaengine_member/api/cache.dart';
import 'package:pfaengine_member/api/client.dart';
import 'package:pfaengine_member/screens/dashboard.dart';
import 'package:pfaengine_member/screens/family.dart';
import 'package:pfaengine_member/screens/projection.dart';
import 'package:pfaengine_member/screens/topup.dart';
import 'package:pfaengine_member/screens/transfer_tracking.dart';

http.Response json(Object body, [int status = 200]) =>
    http.Response(jsonEncode(body), status,
        headers: {'content-type': 'application/json'});

ApiClient apiWith(MockClient mock) => ApiClient(
      baseUrl: 'http://gateway.test',
      tenantId: 'demo-pfa',
      client: mock,
      maxRetries: 0,
    );

/// Gateway covering the Wave-9 routes plus the dashboard staples.
MockClient wave9Gateway() => MockClient((req) async {
      switch (req.url.path) {
        case '/api/v1/members/m-1/balance':
          return json({'member_id': 'm-1', 'balance_kobo': 987650});
        case '/api/v1/members/m-1/statement':
          return http.Response('no statement', 404);
        case '/api/v1/funds/performance':
          return json({'performance': {}});
        case '/api/v1/members/m-1/retirement-projection':
          return json({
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
              },
              {
                'year': 2046,
                'age': 61,
                'balance_kobo': 3800000000,
                'annual_draw_kobo': 182760000,
              },
            ],
          });
        case '/api/v1/members/m-1/retirement-view':
          return json({
            'rsa': {
              'balance_kobo': 987650,
              'fund_id': 'II',
              'fund_name': 'Fund II',
            },
            'fcy': {'balance_cents': 120050, 'currency': 'USD'},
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
          });
        case '/api/v1/members/m-1/fcy/balance':
          return json({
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
          });
        case '/api/v1/transfers/tr-9/tracking':
          return json({
            'transfer_id': 'tr-9',
            'status': 'IN_PROGRESS',
            'quarter': '2026Q1',
            'etd':
                DateTime.now().add(const Duration(days: 45)).toIso8601String(),
            'milestones': [
              {
                'at': '2025-12-01T09:00:00Z',
                'status': 'REQUESTED',
                'note': 'member initiated',
              },
              {'at': '0001-01-01T00:00:00Z', 'status': 'SETTLED', 'note': ''},
            ],
          });
        case '/api/v1/contributions/instant':
          final body = jsonDecode(req.body) as Map<String, dynamic>;
          if (body['rail'] == 'nip') {
            return json({
              'reference': 'ref-nip-1',
              'rail': 'nip',
              'nip_instruction': {
                'bank_name': 'Providus Bank',
                'bank_code': '101',
                'account_number': '0123456789',
                'account_name': 'PFAEngine Collections',
                'amount_kobo': 500000,
                'session_id': 'sess-ref-nip-1',
              },
              'status': 'pending',
            });
          }
          return json({
            'reference': 'ref-ps-1',
            'rail': 'paystack',
            'authorization_url': 'https://paystack.test/pay/ref-ps-1',
            'status': 'pending',
          });
        case '/api/v1/succession/nominations':
          return json({
            'id': 'n-1',
            'member_id': 'm-1',
            'version': 3,
            'beneficiaries': [
              {
                'name': 'Bola',
                'relationship': 'spouse',
                'phone': '0803',
                'share_bps': 10000,
              }
            ],
            // yesterday → stale (G13 nudge must show)
            'next_reconfirm_due': DateTime.now()
                .subtract(const Duration(days: 1))
                .toIso8601String(),
            'superseded': false,
          });
        default:
          return http.Response('not found', 404);
      }
    });

void main() {
  testWidgets('projection flow: slider presets → result card + assumptions',
      (tester) async {
    final api = apiWith(wave9Gateway());
    await tester.pumpWidget(
        MaterialApp(home: ProjectionScreen(api: api, memberId: 'm-1')));
    // Debounce timer (350ms) fires the projection call.
    await tester.pump(const Duration(milliseconds: 400));
    await tester.pumpAndSettle();

    expect(find.text('Wetin my pension go be?'), findsOneWidget);
    expect(find.text('₦5k'), findsOneWidget);
    expect(find.text('₦152,300.00'), findsOneWidget);
    expect(find.textContaining('no be promise'), findsOneWidget);
    expect(find.textContaining('age 85'), findsOneWidget);
  });

  testWidgets('dashboard one retirement view card + FCY card in dollars',
      (tester) async {
    final api = apiWith(wave9Gateway());
    await tester.pumpWidget(MaterialApp(
        home: DashboardScreen(
            api: api, memberId: 'm-1', cache: MemoryCacheStore())));
    await tester.pumpAndSettle();

    expect(find.text('All my pension money'), findsOneWidget);
    expect(find.text('Fund II'), findsWidgets);
    expect(find.text('NSITF credit'), findsOneWidget);
    expect(find.text('₦461,376.50'), findsOneWidget); // naira total
    // USD shown as dollars, never converted.
    expect(find.text('\$1,200.50'), findsWidgets);
    // FCY card: source account type + NFIU note.
    expect(find.textContaining('NRNOA'), findsOneWidget);
    expect(find.textContaining('NFIU'), findsOneWidget);
  });

  testWidgets('top-up: rail picker + NIP instruction + reference',
      (tester) async {
    final api = apiWith(wave9Gateway());
    await tester
        .pumpWidget(MaterialApp(home: TopUpScreen(api: api, memberId: 'm-1', cache: MemoryCacheStore())));
    await tester.pumpAndSettle();

    expect(find.text('Card (Paystack)'), findsOneWidget);
    expect(find.text('OPay'), findsOneWidget);
    expect(find.text('Bank transfer (NIP)'), findsOneWidget);

    // Pick the NIP rail via the RadioGroup handler (pointer taps can hit
    // the missing ink_sparkle shader asset in the sandbox build).
    tester
        .widget<RadioGroup<String>>(find.byType(RadioGroup<String>))
        .onChanged('nip');
    await tester.pump();
    // Submit via the button handler for the same reason.
    tester.widget<FilledButton>(find.byType(FilledButton)).onPressed!();
    await tester.pumpAndSettle();

    expect(find.textContaining('0123456789'), findsOneWidget);
    expect(find.textContaining('ref-nip-1'), findsWidgets);
  });

  testWidgets('top-up: EFCC note appears at ₦5m and above', (tester) async {
    final api = apiWith(wave9Gateway());
    await tester
        .pumpWidget(MaterialApp(home: TopUpScreen(api: api, memberId: 'm-1', cache: MemoryCacheStore())));
    await tester.pumpAndSettle();
    await tester.enterText(find.byType(TextField), '5000000');
    await tester.pump();
    expect(find.textContaining('EFCC'), findsOneWidget);
  });

  testWidgets('transfer tracking: timeline with quarter + ETD countdown',
      (tester) async {
    final api = apiWith(wave9Gateway());
    await tester.pumpWidget(MaterialApp(
        home: TransferTrackingScreen(api: api, transferId: 'tr-9')));
    await tester.pumpAndSettle();

    expect(find.text('IN_PROGRESS'), findsOneWidget);
    expect(find.textContaining('2026Q1'), findsOneWidget);
    expect(find.textContaining('days remain'), findsOneWidget);
    expect(find.text('REQUESTED'), findsOneWidget);
    expect(find.text('SETTLED'), findsOneWidget);
  });

  testWidgets('family: staleness nudge shows for stale nomination',
      (tester) async {
    final api = apiWith(wave9Gateway());
    await tester
        .pumpWidget(MaterialApp(home: FamilyScreen(api: api, memberId: 'm-1')));
    await tester.pumpAndSettle();
    expect(find.textContaining('don pass 1 year'), findsOneWidget);
  });
}
