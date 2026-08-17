(function () {
	'use strict';

	var toggle = document.querySelector('.nav-toggle');
	var links = document.querySelector('.nav-links');

	if (!toggle || !links) return;

	toggle.addEventListener('click', function () {
		var isOpen = links.classList.toggle('open');
		toggle.setAttribute('aria-expanded', isOpen ? 'true' : 'false');
		document.body.style.overflow = isOpen ? 'hidden' : '';
	});

	links.querySelectorAll('a').forEach(function (link) {
		link.addEventListener('click', function () {
			links.classList.remove('open');
			toggle.setAttribute('aria-expanded', 'false');
			document.body.style.overflow = '';
		});
	});
})();
