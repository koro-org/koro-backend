# Yük testi (OPS-005)

Pilot akışlarının k6 senaryoları ve onları GitHub Actions'ta koşturan elle tetiklenen iş
(`.github/workflows/loadtest.yml`). Test, gerçek `koro api` ve `koro worker` süreçlerini PostgreSQL 18, Redis 8,
SeaweedFS (S3) ve Mailpit ile `docker compose` içinde, sentetik demo verisinin (`koro seed demo`) üzerinde ölçer.
Ölçüm PR'da ya da push'ta **koşmaz**; ilgili PR'larda yalnız hazırlığın bozulup bozulmadığı denenir (aşağıda, "PR'da
hazırlık denemesi"). Geliştirici makinesinde de koşturulmaz (bütün yığın + k6 birkaç çekirdeği dakikalarca
doldurur).

| Dosya | Ne |
|---|---|
| `compose.yaml` | Test ortamı: altyapı + `deploy/Dockerfile` imajıyla api/worker; tek seferlik kurulum adımları (`setup` profili) |
| `prep.sql` | Seed sonrası hazırlık (yalnız yönetici yüzeyinin yapacağı iki şey; aşağıda) + `pg_stat_statements` |
| `students.sql` | k6'nın oturum açtığı demo öğrencilerin listesi (JSON) |
| `bulk.sql` | Süzgeçli listelerin hacmi (BE-193): veritabanında `generate_series` ile 10 000 etkinlik + 1 000 kulüp |
| `pg-top.sql` | Koşu sonunda en pahalı 25 sorgu: `queryid`'li tablo + kesilmemiş metin (BE-301) |
| `install-k6.sh` | k6'nın sabit sürümü (SHA-256) ve kurulumu |
| `prepare.sh` | Bucket'lar, migration, seed, `prep.sql`, öğrenci listesi, `bulk.sql`; `loadtest.yml` ve PR işi aynısını koşar |
| `verify.sh` | k6'nın `verify` profili ve çıkış kodunun açıklaması (PR işi) |
| `k6/main.js` | k6 giriş noktası: seçenekler, `setup`, senaryolar, `handleSummary` |
| `k6/lib/config.js` | Profiller, senaryo seçimi, eşikler |
| `k6/lib/setup.js` | Senaryoların ortak hazırlığı (gerçek API üzerinden) |
| `k6/lib/scenarios.js` | Senaryo fonksiyonları |
| `k6/lib/api.js`, `totp.js`, `summary.js` | HTTP yardımcıları, RFC 6238 TOTP, Markdown özeti |

## Nasıl tetiklenir

GitHub → **Actions → loadtest → Run workflow** (yalnız `main` ya da bir dal seçilerek). Komut satırından:

```bash
gh workflow run loadtest.yml -R koro-org/koro-backend -f profile=pilot
gh workflow run loadtest.yml -R koro-org/koro-backend -f profile=smoke -f scenarios=checkin,orders
gh workflow run loadtest.yml -R koro-org/koro-backend -f profile=stress -f rate_limits=true
gh workflow run loadtest.yml -R koro-org/koro-backend -f profile=smoke -f scenarios=lists -f list_rows=10000
gh run watch -R koro-org/koro-backend    # son koşuyu izle
```

| Girdi | Varsayılan | Ne |
|---|---|---|
| `profile` | `pilot` | `smoke` (~2 dk, betik doğrulaması) · `pilot` (2 dk artış + 10 dk kararlı + 30 sn iniş) · `soak` (30 dk kararlı, raporun dayanıklılık testi) · `stress` (5 basamakta pilot yükünün ~2,5 katına, dirsek noktasını bulmak için) |
| `scenarios` | `all` | Virgüllü liste: `browse,signup,register,checkin,orders,discovery,lists` |
| `list_rows` | `10000` | `bulk.sql`'in ürettiği etkinlik sayısı (kulüp = onda biri; `0` = üretme; 0–100 000) |
| `vus` | profilinki | `browse`'un tepe VU sayısı (1–5000) |
| `duration` | profilinki | Kararlı evrenin süresi (`90s`, `5m` …; `stress`'te basamak başına) |
| `rate_limits` | `false` | `true`: API `RATE_LIMIT_ENABLED=true` ile açılır (aşağıda) |

İş süresi: imaj derlemesi + ortamın kurulması ~4–6 dk, `setup` ~1 dk, üstüne profilin süresi; zaman aşımı 90 dk.
Aynı anda tek koşu (`concurrency: loadtest`). koro-backend public olduğundan standart runner dakikası ücretsizdir;
repo private'a dönerse `pilot` bir koşu ~20 dk harcar.

## PR'da hazırlık denemesi (OPS-049)

`ci.yml`'deki `loadtest-prep` işi bu yığını kurar, `prepare.sh`'yi ve k6'yı `PROFILE=verify` ile koşar: `setup` ve senaryo
başına 3–30 yineleme. Süre, hız ve gecikme **değerlendirilmez**; işi yalnız `setup`'ın düşmesi, bir check'in kalması ya da bir
yinelemenin sonuna varmaması kırmızı yapar. `verify`'da ayrıca:

- senaryolar dalları rastgele değil sırayla dolaşır (her okuma, her süzgeç, her izleyen istek), düşünme süresi yoktur;
- `setup`'ın ölçümde uyarıyla geçtiği eksikler (giriş yapamayan öğrenci, eksik bilet, rıza metni) hatadır.

İş yalnız hazırlığı bozabilecek yollar değişince koşar; liste ve gerekçesi `ci.yml`'in `gate` işindedir. `openapi/` ve
`db/migrations/` listede **yoktur**: oradan gelen bir bozulmayı yine elle başlatılan koşu gösterir. İkili, koşucuda `security`
işinin Go önbelleğiyle derlenir; imajın son aşaması `deploy/Dockerfile`'dandır.

| k6 çıkışı | Anlamı | Bakılacak yer |
|---|---|---|
| 107 | `setup` düştü | k6 çıktısının son satırındaki hata; API değiştiyse `k6/lib/setup.js` de değişmeli |
| 99 | Beklenmeyen yanıt ya da yarıda kalan yineleme | "Kalan check'ler" ve "Eşikler" tabloları; `k6/lib/scenarios.js` |

## Senaryolar

Karışım okuma ağırlıklıdır; okuma kapalı modeldir (düşünme süreli VU'lar), yazma akışları açık modeldir (saniyedeki
varış hızı sabit: API yavaşlayınca sunulan yük azalmaz). Pilot ölçeği: 2–3 üniversite, 10–20 kulüp, birkaç bin
öğrenci (Teknik Rapor §8.5'in "500 eşzamanlı kullanıcı" hedefi).

| Senaryo | Akış | Pilot | Gerekçe |
|---|---|---|---|
| `browse` | Öğrenci: akış %35 (¼'ünde 2. sayfa), etkinlik listesi %20 (filtreli/sayfalı), etkinlik detayı %20, kayıtlarım %10, kulüpler %8, `/me` %7. Her beşinci VU oturumsuz ziyaretçi: yalnız etkinlik listesi/detayı. Düşünme süresi 3–7 sn. | 400 VU (~80 istek/sn) | Tepe saatte ~500 eşzamanlı kullanıcının çoğu okur |
| `signup` | Kayıt (`POST /auth/register`) → doğrulama e-postası Mailpit'ten → `email-verifications/confirm` → giriş → `/me` | 1/sn | Açılış günü ~1000 kayıt, tepede ~1/sn |
| `register` | Öğrenci etkinliğe kayıt olur (`Idempotency-Key`), %30'u biletini açar | 5/sn | Popüler bir etkinlik duyurusu: 300 koltuk ~1 dakikada |
| `checkin` | Görevli (event staff, `scanner`) QR okutur; %20'sinde kapı sayacı (`check-ins/stats`) | 2/sn | 300 kişi 3 kapıdan ~3 dakikada |
| `orders` | Şirket sahibi (TOTP'li oturum) sipariş verir → havale talimatı (referans = sipariş no, IBAN) → sipariş detayı → iptal | 0,2/sn | Seyrek; yol çalışsın diye sıfırın üstünde |
| `discovery` | İK (recruiter, %70) ve şirket sahibi keşif araması (üniversite/sınıf filtresi), %30'unda takma adlı profil | 1/sn | Birkaç işe alımcı sayfa çeviriyor |
| `lists` | Süzgeçli public listeler, `bulk.sql` hacminin üstünde (BE-193): etkinlikte `q` (Türkçe büyük/küçük harf çeşitleriyle), kategori, şehir, üniversite, tarih aralığı ve bunların birleşimi (kategori + şehir/üniversite + tarih, bazen biçim ya da sözcük); kulüplerde `q`, kategori, üniversite, ad sırası. ¼'ünde aynı süzgeçle 2. sayfa. Çoğu oturumsuz ziyaretçi, ⅓'ü (varsa) öğrenci oturumu | 10/sn | Web'in etkinlik/kulüp süzgeç formu (WEB-069); BA §6.3 "10 000 kayıtla < 1 sn" |

Toplam ~500 VU (400 `browse` + açık modellerin uçuştaki VU'ları). `stress` her hızı ×5, `browse`'u 1000 VU'ya çıkarır.

### Ortak hazırlık (`k6/lib/setup.js`, gerçek API)

- `students.sql` listesindeki demo öğrencilerin (18+, doğrulaması etkin, ~280) hepsi mobil istemci olarak oturum açar
  (`X-Koro-Client: mobile`, Bearer token; cookie olmadığı için CSRF yok). Kulüp yöneticisi `demo.kulup`, şirket sahibi
  `demo.sirket` (TOTP kaydı + onayı: sipariş `company_admin` için MFA ister), İK `demo.ik` (keşif, MFA gerekmez).
  TOTP onayı oturumun belirtecini yeniler, isteği yapan belirteç düşer (BE-302): hazırlık yanıtın `X-Koro-Session-Token`
  başlığındaki yeni belirteçle sürer, başlık yoksa durur.
- Ana kulübe kapasitesi 100 000 olan kayıt etkinlikleri: sayıları, koşunun bütün kayıtları farklı (öğrenci, etkinlik)
  çiftine düşecek kadar (`hız × süre / öğrenci + 1`, en çok 60). Çiftler biterse yanıt `409 events.already_registered`
  olur; beklenen yanıt sayılır, `koro_registration_repeats`'te görünür.
- Bir kapı etkinliği: 3 öğrenci `scanner` görevli yapılır, ~250 öğrenci kayıt olup biletini (QR) alır. Bütün biletler
  okutulunca kapı tekrar okutmaya geçer (`already_checked_in`, 200).
- 60 öğrenci keşfe açılır (`PATCH /me/privacy`, `discovery_profile` açık rıza metniyle; ayar ve rıza kaydı uygulamada
  aynı işlemde).
- `lists` açıksa bir yoklama: `GET /events?q=Robotik&limit=100`; `LIST_ROWS ≥ 1000` iken 20 satırdan azsa uyarı
  (bulk.sql koşmamış demektir). Sayı özette görünür.
- Siparişler demo seed'in Model A havale tekliflerinden (`demo_targeted_post`, `demo_club_sponsorship`; 9'ar adet);
  her sipariş hemen iptal edildiği için adet teklife döner. Örtüşen siparişlerde `409 catalog.sold_out` beklenen yanıttır
  (`koro_orders_sold_out`). Hizmet kodu yetmez: Model C doğrudan teklifi (`db/seed/commerce_direct.go`) de
  `demo_club_sponsorship` satar ve onaylı banka hesabı olmayan demo payee yüzünden detay/talimat
  `409 parties.no_approved_account` döner. Teklif kartı modeli göstermediği için setup her aday teklife bir yoklama
  siparişi verip hemen iptal eder ve yalnız `model_code: A` olanları kullanır.

### `prep.sql` neden var

Demo seed iki şeyi içermiyor ve ikisi de normalde yönetici yüzeyinden (parola sıfırlama + TOTP + dört göz) gelir:
`discovery_profile` için yayımlanmış bir açık rıza metni (öğrencinin keşfe açılması bunu ister) ve demo şirketine
`discovery_access` hakkı (keşif araması bunu ister). Bu iki satır test veritabanına doğrudan yazılır; geri kalan her şey
(rıza, kayıt, sipariş …) API'den geçer. Üretim kodu değişmez.

### `bulk.sql` (BE-193): 10 000 kayıtlık liste verisi

Demo seed'de 34 etkinlik ve 24 kulüp var; süzgeçli listenin 10 000 kayıtta ölçülmesi için (BA §6.3, uyum denetimi E-5)
iş, `prep.sql`'den sonra veritabanında `generate_series` ile üretir (repoda büyük dosya yok):

- `clubs` sentetik kulüp (varsayılan 1 000; `list_rows / 10`): etkin, sahiplenilmiş, üniversitelere dağılmış, yalnız
  hassas olmayan kategoriler; adı konu + numara ("Robotik Kulübü 123").
- `events` etkinlik (varsayılan 10 000): bu kulüplerin, demo kulüplerinin (hassaslar hariç) ve üniversitelerin; %80
  önümüzdeki 240 güne yayılmış yayımlı (her 50'de biri iptal), %20 son 180 günde bitmiş (`completed`); %90 herkese açık,
  %5 üniversiteye özel, %5 yalnız üyelere; her kategori, üç biçim, on şehir; adı konu + tür + numara ("Robotik
  Atölyesi 123"); çevrim içi bağlantılar `example.test`.

Liste uçları yalnız bu tabloları okuduğundan satırlar doğrudan yazılır; yazma yolları (kayıt, bilet, sipariş) k6 ile
API'den ve demo seed'in kendi etkinlikleri üzerinde ölçülür. Satırlar sentetiktir: kişi, adres, gerçek kurum yok.
Sonunda `ANALYZE` (planlayıcı hacmi görsün). İdempotent.

## Rate limit

Bütün k6 trafiği tek makineden gelir; üretimdeki IP başına sınırlar (genel 300/dk, giriş 120/dk, anonim yazma 120/dk …,
`internal/platform/ratelimit`) açıkken test birkaç saniyede 429'a döner. Oturumlu istek genel sınırda IP'yi değil hesabı
sayar (hesap başına 300/dk; IP başına yalnız oturumlu isteklerin geniş ön kovası `session_ip` 6000/dk, BE-264). Başarısız
girişi identity ayrıca sayar (`auth_login_fail`, IP başına 30/dk, BE-272; `RATE_LIMIT_ENABLED=false` iken de). Bu yüzden:

- **Varsayılan (`rate_limits=false`):** API `RATE_LIMIT_ENABLED=false` ile açılır (yalnız `APP_ENV=dev`'de izinli;
  `config/ratelimit.go`). Uygulamanın kapasitesi ölçülür; sınırlayıcının Redis çağrısı ölçüme girmez.
- **`rate_limits=true`:** sınırlar açık. Compose ağı `TRUSTED_PROXIES`'te olduğundan API istemci IP'sini
  `X-Forwarded-For`'dan alır; k6 her sanal kullanıcıya RFC 2544 aralığından (`198.18.0.0/15`) ayrı bir IP verir
  (kayıt uçlarında IP başına özel sınır yok, BE-263; her kayıt ayrı adresle: adres başına 5/saat). Üretimdeki
  Traefik arkası durumun benzeridir. Aktör başına sınırlar (okuma 600/dk, yazma 120/dk, QR 120/dk, arama 60/dk)
  gerçek değerleriyle çalışır; 429 bu kipte beklenen yanıt sayılır ve `koro_rate_limited`'te görünür (`stress`'te
  görevli başına QR sınırı aşılır: beklenen).

İki kip de yalnız ortam değişkeniyle seçilir; sınır değerleri koddaki sabitlerdir (`ratelimit.Rules`).

## Kayıt e-postası bütçesi

Ürün, kaydın doğurduğu e-postaları platform genelinde sınırlar (BE-265; `internal/identity/signup_mail.go`): varsayılan
300/saat ve 2000/gün, bir kaynağa (IP) en çok yarısı; bütçe dolunca kayıt yine 202 döner, e-posta kuyrukta bekler. Bu sınır
`RATE_LIMIT_ENABLED=false` iken de geçerlidir. Senaryolar ise saatte 3600 (`pilot`, `soak`) ile 18 000 (`stress`) hızında
kayıt açar; varsayılanla `pilot` yaklaşık 6. dakikadan sonra e-posta alamaz (22 Aralık koşusu: 649 kaydın 292'si).

Bu yüzden `compose.yaml` ürün varsayılanından **bilerek ayrılır**: `IDENTITY_SIGNUP_EMAIL_BUDGET_PER_HOUR=36000`,
`_PER_DAY=72000`. Saatlik değer en hızlı profilin iki katıdır; böylece tek kaynağın payı (18 000) da bütün kayıtlara yeter.
Kaynak payı zaten takılmaz: k6 her kaydı ayrı IP'den açar. Koşu e-posta yolunun hızını ölçer, bütçeyi değil; bütçenin
davranışı `internal/identity` testlerindedir. `config.js`'te kayıt hızı artarsa bu iki değer de artmalıdır.

E-posta gelmezse önce `OPS-005-worker-metrics.txt` ve `OPS-005-api-metrics.txt`'te
`koro_signup_emails_total{kind,outcome}`'a bakın: worker'da `deferred` platform bütçesi, api'de `dropped` kaynak payı
demektir (worker logundaki `task deferred` satırı kuralın adını da yazar). Gelmeyen e-postayı bekleyen sanal kullanıcılar
Mailpit'i saniyede birkaç kez yokladığından böyle bir koşunun **öteki süreleri de şişer**; başka koşuyla kıyaslamayın.

## Eşikler ve gerekçesi

Kaynak: Teknik Rapor §8.5 ("500 eşzamanlı kullanıcıda okuma p95 < 300 ms, yazma p95 < 800 ms, hata < %1"). Ölçüm, bütün
yığının ve k6'nın tek 4 vCPU'luk runner'ı paylaştığı kötümser bir düzende yapılır; eşik bu düzende geçiyorsa pilot
sunucularında (ayrı makineler) pay vardır.

| Metrik | Eşik | Neden |
|---|---|---|
| `http_req_failed` | < %1 | Beklenmeyen her durum kodu (5xx, yanlış 4xx); beklenen 409/429 sayılmaz |
| `checks` | > %99 | Gövde doğrulamaları (kayıt `confirmed`, tarama `ok`, referans = sipariş no …) |
| `http_req_failed{name:…}` (uç başına) ve `checks{scenario:…}` (senaryo başına) | < %1, > %99 | Koşunun tamamındaki oranı okumalar belirler: `pilot`'ta 84 000 isteğin 675'i kayıttır, hepsi düşse iki genel eşik de geçer (BE-299) |
| `koro_signup_email_arrived` | > %99 | Doğrulama e-postası 30 sn'de geldi. Gecikme eşiği yalnız gelenleri görür. Sınır raporun hata hedefidir (< %1): `pilot`'ta en çok 6 kayıp. Bütçe dolmayan iki pilot koşusunda (8 Kasım) 1349 e-postanın hepsi geldi; `smoke`'ta (~15 kayıt) tek kayıp koşuyu kırar |
| okuma (`kind:read`) | p95 < 300 ms, p99 < 1 s | Rapor hedefi |
| yazma (`kind:write`) | p95 < 800 ms, p99 < 2 s | Rapor hedefi |
| kimlik (`kind:auth`: kayıt, e-posta onayı, giriş) | p95 < 1,5 s | argon2id bilerek yavaştır ve `PASSWORD_HASH_CONCURRENCY` (4) ile sınırlıdır; kayıt ayrıca en az `identity.AnswerFloor` (500 ms, BE-200) sürer |
| `checkin` | p95 < 500 ms | Kapıda insan bekler; yazma eşiğinden sıkı |
| `discovery_search` | p95 < 800 ms | En ağır okuma (aday taraması + sıralama + audit) |
| süzgeçli liste (`kind:list`) ve her süzgeç ayrı (`events_filter_*`, `clubs_filter`) | p95 < 1 s | BA §6.3 "10 000 kayıtla yanıt süresi < 1 sn" (uyum denetimi E-5); süzgeç başına eşik, yavaş bir süzgeç hızlıların arkasına saklanmasın diye |
| `koro_signup_email_ms` | p95 < 15 s | Gelen doğrulama e-postası: outbox → worker → SMTP (aktarıcı 1 sn'de bir) |

`http_req_failed` kalırsa hangi ucun hangi durumla düştüğü `OPS-005-k6.json.gz` artifact'ındadır: `http_req_failed` noktalarında değeri 1 olanları `name` ve `status` etiketine göre sayın (BE-201'de sorun, süzgeçli `events_list` sayfasının imlecinin süzgeçsiz istenmesiydi: 422 `page.invalid_cursor`).

Uç başına p50/p95/p99 tablosu, eşiği olmayan uçlar için de özette yer alır (`max>=0` boş eşikleri bunun içindir).
`stress`'te eşiklerin kalması beklenir: amaç hangi basamakta, hangi uçta bozulduğunu görmektir.

## Sonuç nasıl okunur

- **Job summary:** eşik tablosu (geçti/KALDI; uç başına hata eşiği yalnız kalırsa), uç tablosu (beklenmeyen yanıt oranıyla), akış göstergeleri (e-posta gecikmesi, tekrar kayıt, tükenen
  teklif, 429, süzgeçli liste: veri hacmi, yoklama, dönen satır, boş sayfa), kalan check'ler, `pg_stat_statements`'tan toplam süreye göre ilk 10 sorgu. İş, k6 bir eşik yüzünden
  çıkarsa (çıkış 99) kırmızı biter; artifact yine yüklenir.
- **Artifact `OPS-005-loadtest-<run>-<deneme>`** (14 gün):
  - `OPS-005-report.html`: k6 web dashboard raporu (zamana göre gecikme/istek/VU grafikleri; tarayıcıda aç),
  - `OPS-005-summary.json` / `.md`: k6 özet verisi ve yukarıdaki Markdown,
  - `OPS-005-k6.json.gz`: ham k6 örnekleri (JSON satırları; `zcat … | jq` ile süz),
  - `OPS-005-api-metrics.txt`, `OPS-005-worker-metrics.txt`: koşu sonundaki Prometheus `/metrics` görüntüsü,
  - `OPS-005-pg-top.txt`: en pahalı 25 sorgu; üstte `queryid`'li tablo (seçim listesi kısaltılır, süzgeçler görünsün
    diye), altta her `queryid`'in tam metni,
  - `OPS-005-runner.txt`: runner'ın CPU modeli, mantıksal çekirdek sayısı, belleği,
  - `OPS-005-docker-stats.log` (15 sn'de bir konteyner CPU/bellek), `OPS-005-resmon.log` (runner belleği/yükü),
    `OPS-005-compose.log.gz` (bütün konteyner logları), `OPS-005-k6.log`.
- **İş günlüğü** (artifact'tan uzun durur): `Runner hardware` adımında CPU modeli ve çekirdek sayısı, `Collect diagnostics`
  adımında `pg-top`'un tamamı. İki koşuyu kıyaslamadan önce CPU satırının aynı olduğuna, sonra aynı `queryid`'in `mean_ms`
  ve `calls` değerlerine bakın: `mean_ms` runner'ı ya da planı, istek başına `calls` kodu gösterir. `queryid` aynı
  PostgreSQL ana sürümünde koşudan koşuya aynıdır (tablolar adıyla girer); koda gömülü fonksiyon çağrısı olan sorgularda
  (ör. `koro_norm`) araya göç girince değişebilir, o zaman tam metinle eşleyin (BE-301).
- Karşılaştırma: aynı profil ve commit'ler arasında göreli bakın (runner donanımı koşudan koşuya biraz değişir).
  p95 artarken CPU'yu dolduran konteyner `docker-stats`'ta, yavaşlayan sorgu `pg-top`'ta görünür.

## Kişisel veri ve sırlar

Bütün veri sentetiktir (`@example.test`, `testutil/fake` adları; yeni hesaplar `yuk.<koşu>.<n>@example.test`). Ortamın
bütün değerleri `.env.example`'ın geliştirme yer tutucularıdır; demo parolası (`KORO_DEMO_PASSWORD`) yalnız bu atılık
ortamı açar. `pg-top.sql` yalnız SELECT/INSERT/UPDATE/DELETE/MERGE/WITH metnini yazar
(sabitleri `pg_stat_statements` `$n`'e çevirir); yardımcı komutların (ör. `ALTER ROLE … PASSWORD`) metni günlüğe düşmez.
Özet JSON'dan `setup_data` (oturum token'ları) çıkarılır; öğrenci listesi artifact'e konmaz.

## Bakım

- k6 sürümü: `install-k6.sh`'de `version` + `sha256` (sürüm sayfasındaki `k6-vX.Y.Z-checksums.txt`'den
  `linux-amd64.tar.gz` satırı).
- Yeni bir pilot akışı: `k6/lib/scenarios.js`'e fonksiyon, `config.js`'te `ALL_SCENARIOS`, profil hızları ve
  `ENDPOINTS` (uç adı → `read|write|auth|list`), `verify` profilinde yineleme sayısı, `main.js`'te export, workflow'un girdi doğrulamasına ad.
- Yerel deneme gerekirse (önerilmez; Mac yük kuralı): `scripts/serial.sh` kilidiyle, `profile=smoke`, workflow'daki
  adımların aynısı (`docker compose -f loadtest/compose.yaml …`), bitince `docker compose … down -v`.
