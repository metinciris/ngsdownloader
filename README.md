# NGS Downloader — Go / Yerel web paneli

GenCloudDrive paylaşım klasörleri için ayrı, bağımsız **pilot v0.1.3**. Önce doğruluk, ardından kesintiye dayanıklılık ve sunucuya zarar vermeden hız. Eski Python tabanlı NGS indiriciyi değiştirmez.

## Windows 10/11 ve Linux (64 bit)

1. [Releases](https://github.com/metinciris/ngsdownloader/releases) sayfasından işletim sisteminize uygun programı alın. İlk sürüm pilot (pre-release) olarak yayımlandı; sonraki numaralı sürümler otomatik güncelleme kanalı üzerinden alınabilir.
2. Windows'ta `ngsdownloader-windows-amd64.exe` dosyasını yazma izniniz olan bir kullanıcı klasörüne koyup çalıştırın (Python kurulumu gerekmez). Linux'ta `chmod +x ngsdownloader-linux-amd64` ve ardından çalıştırın.
3. Varsayılan tarayıcınızda yerel panel açılır. GenCloudDrive paylaşım adresini, varsa paylaşım parolasını, hedef klasörü **Klasör seç…** düğmesi ile seçin veya yolu elle girin. Windows seçici yerel PowerShell/WinForms kullanır; Linux’ta zenity bulunmalıdır.
4. Otomatik bağlantı modunu seçin veya 1–4 bağlantı arasından manuel seçim yapın. Aktarım sırasında değiştirebilirsiniz.
5. Hedef klasör doluysa veya eski aktarım kayıtları varsa başlamadan önce **Doğrula ve devam et** veya **Yeni klasör seç** seçeneği gösterilir. Onaysız aktarım başlamaz; mevcut dosyalar otomatik silinmez veya değiştirilmez.
6. Durdurup yeniden çalıştırdığınızda aynı kaynak bağlantısı ve hedef klasörle devam edin. Tarayıcıyı kapatmak indirmeyi durdurmaz. Programı kapatmadan önce panelden durdurmak önerilir.

## Doğruluk ve kesinti yönetimi

- WebDAV ile klasör ağacı, dosya boyutları, ETag ve sunucunun bildirdiği checksum bilgileri listelenir. Standart dosyaya özel `.md5`, `.md5sum`, `.sha1`, `.sha256` yan dosyaları önce alınır; çelişki varsa aktarım başlamaz.
- Her 64 MiB blok diske senkronize edilir ve SHA-256 kontrol noktası kaydedilir. Yeniden başlatmada kayıtlı bloklar yerel diskten bağımsız okunur; bozuk/eksik son blok tekrar alınır.
- Devam için HTTP 206, kesin Content-Range ve bilinen kaynak kimliği (güçlü ETag veya kaynak checksum) gereklidir. Kaynak değişmişse eski parçalar korunur. 
- Tam dosya yeniden ağdan indirilmez. Yerel diskte tek tam okuma ile kaynak checksum, SHA-256 blokları ve sıkıştırılmış GZIP/BGZF dosyalarında CRC denetlenir. BAM içeriğinin klinik/biyoinformatik geçerliliği ayrıca değerlendirilmelidir.
- Kaynak checksum olmayan dosyalar **Yerel bütünlük OK** olarak etiketlenir; bunlar bağımsız kaynak doğrulaması sayılmaz. Kaynak checksum dosyasının kendisi kontrol kaydı olarak işaretlenir.
- Önceki indiricinin hedefinde mevcut olan checksum, rapor ve diğer küçük dosyalar (en fazla 2 MiB) kaynak checksum/checkpoint yoksa gerçek kaynak içeriğiyle birebir karşılaştırılır. Eşleşen dosyalar yerinde kalır; çelişen dosyalar değiştirilmez. Büyük FASTQ/BAM dosyaları yeniden indirilmeden kaynak checksum ve yerel CRC ile kontrol edilir; doğrulanamazsa üzerine yazılmaz.
- Doğrulama hatası olan dosya nihai hedefe taşınmaz. Mevcut dosya üzerine yazılmaz. Çelişkili kaynak veya yanlış checksum durumunda parçalar korunur; bu pilotta otomatik silip baştan indirme yoktur. İnceleme sonrası yeni hedef ile yeniden denenebilir.
- `_NGS_GO_STATE` klasörü hedefin yanında yerel kalır. Devam edilecekse silinmemelidir. Hedef ve kayıt aynı disk biriminde olmalıdır.

## Hız ve sunucu koruması

- Ayrı yapay hız testi veya ikinci kontrol indirmesi yoktur; gerçek veri akışından ölçüm alınır.
- Otomatik mod 2 bağlantı ile başlar. Yeterince kararlı ve dolu akışta 3 bağlantı denenir, toplam hız anlamlı artmıyorsa 2'ye dönülür. Manuel mod 1–4; bağlantı başına dosya (tek dosya parçalı paralelleştirilmez).
- 429/503 yanıtında tüm yeni istekler durur; Retry-After dikkate alınarak en az 10 dakika beklenir. Sonraki bağlantı sayısı 1'e düşer. Bekleme tarihi yerel kullanıcı ayarına yazılır, yeni iş ve yeniden başlatma ile atlanmaz. Ağ hataları kısa artan gecikmeyle tekrar denenir.
- v0.1.1, 512 KiB tamponla küçük disk yazmalarını birleştirir ve checksum kayıtlarından sonra büyük dosyalara öncelik verir. 64 MiB checkpoint, CRC ve kaynak checksum denetimleri, bağlantı sınırları ve bekleme kuralları aynen korunur. Gerçek hız, GenCloudDrive sunucusu, internet, disk ve dosya büyüklüğüne bağlıdır; gerçek hız artışı henüz ölçülmedi.

## Gizlilik ve güncelleme

Yerel web sunucusu yalnızca 127.0.0.1 üzerinde dinler. Hasta dosyaları, adları, bağlantıları ve parolaları GitHub'a gönderilmez; parola diske yazılmaz. Kaynak dosyalar doğrudan GenCloudDrive'dan yerel hedefe akar. Repo yalnızca yazılımı ve sentetik testleri içerir. Hata bildirimlerinde hasta bilgisi veya paylaşım tokenı paylaşmayın.

Program açılışında GitHub'ın en son kararlı release manifestini HTTPS üzerinden denetler. Daha yeni sürüm varsa doğru işletim sistemi dosyası boyut ve SHA-256 ile doğrulanır; önceki exe yedeklenir. Manifest kontrolü en fazla 5 saniye sürer; yeni sürüm varsa aktarımı ayrı 30 saniyelik süreyle denenir. Başarısız kontrol indirmeyi engellemez. İlk pilot sürümden sonraki kararlı sürümler otomatik alınır. `--no-update` ile devre dışı bırakılabilir. Bu pilotta dijital kod imzası yoktur; güven GitHub hesabına ve TLS'e dayanır.

## Test / build

Go 1.24 veya üstü; ek Go modülü yok. 
```bash
go test -race ./...
go vet ./...
go build -trimpath .
```

GitHub Actions sentetik testler ve Windows/Linux derlemesi çalıştırır; main dalındaki yeni sürüm numarasıyla başarılı test ve derleme sonrasında yeni release üretir; var olan release değiştirilmez. `vX.Y.Z` tag’leri kaynak kod sürümüyle aynı olmalıdır. v0.1.0 pilotu kullanıcı tarafından gerçek paylaşımda çalıştırıldı; v0.1.1 Windows klasör seçicisi, 100 GB gerçek aktarım ve güncelleme kurulumu ayrıca sahada sınanmalıdır. Önce küçük test klasörü, ardından bilinen kaynak checksum'a sahip büyük dosya ile deneme yapılması önerilir.
