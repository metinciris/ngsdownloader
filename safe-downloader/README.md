# NGS Safe Downloader (Python / Windows)

Bu klasör, eski Python tabanlı NGS Safe Downloader v2.7 için ayrı otomatik güncelleme dağıtım alanıdır. Go tabanlı NGS Downloader pilotunu değiştirmez.

`BASLAT_NGS_INDIRICI.bat` dosyasını mevcut Python indirici klasöründeki aynı adlı başlatıcıyla değiştirin. Her açılışta güncelleme manifesti ve paket parçaları HTTPS üzerinden kontrol edilir; paket ve uygulama SHA-256 değerleri eşleşmeden yerel uygulama değiştirilmez.

Burada yalnızca uygulama paketi ve başlatıcı bulunur; gerçek NGS paylaşım adresleri, hastalara ilişkin veriler veya kurum bilgileri yayımlanmaz. v2.7'nin gerçek büyük aktarım hızı ve Windows testi henüz doğrulanmamıştır.
